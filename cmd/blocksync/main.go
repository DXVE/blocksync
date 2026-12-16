// blocksync 命令行入口：sync/setup/status/verify/repair 五个子命令。
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"blocksync/internal/index"
	"blocksync/internal/mirror"
	"blocksync/internal/scan"
	"blocksync/internal/state"
	"blocksync/internal/version"
)

const usageText = `blocksync ` + version.Version + ` —— 大目录/大文件的块级增量同步

版本: ` + version.Version + `

用法:

  blocksync setup                       交互录入本机两个目录，首次必做
  blocksync setup --show                查看当前配置

  blocksync sync <输入目录> <输出目录> [--dry-run]
      把输入目录增量镜像到输出目录：只写发生变化的块。
      反向同步交换两个参数的顺序即可。

  blocksync status [<目录>]             查看该目录的索引与状态
  blocksync verify [<目录>]             全量复算，检查内容与索引是否一致
  blocksync repair [<目录>]             按磁盘实际内容重建索引
  blocksync version                     显示版本号

日常流程（同样可在图形界面中点选完成）:
  blocksync setup                       首次：录入并保存两个目录
  blocksync sync "D:\data\project" "E:\backup\project"
  blocksync setup --show                查看已保存的配置

通用选项:
  --dry-run     测试比对：只报告要同步的内容与具体文件，不写任何数据文件
  --workers N   哈希线程数，默认等于 CPU 核数
  --lb BYTES    读取块大小，默认 4194304（4 MiB），只影响并行读取粒度
  --sb BYTES    细块大小，默认 32768（32 KiB），两端必须一致
  --yes         跳过首次同步、含删除、输入为空时的人工确认（供脚本调用）
  --allow-mass-delete  删除数量超过安全上限时仍继续（确认无误再用）
  --log-file P  把本次的全部输出（含进度与错误）另写一份到文件 P；不给时
                sync/repair 自动写进本机日志目录

镜像语义: 输出端同名的文件一律以输入为准覆盖，目标更长就按输入长度截短，
不做“哪边更新”的判断。方向由参数或配置决定。每次写入后立即复读校验。
删除的文件移入输出目录下的 .blocksync/trash/<时间>/，保留 30 天，可手工找回。

源目录保护: 输入目录与输出目录相同、或互相包含时直接拒绝；每次写入与删除
都会复核路径，确保不落在输入目录内。首次同步、需要删除文件、或输入目录为空
时，会先列出计划并要求确认。
`

func main() {
	os.Exit(runCLI(os.Args[1:]))
}

// runCLI 执行一次命令行调用并返回退出码。
// 日志文件在这里统一接管标准输出与标准错误，子命令无需关心日志去向。
func runCLI(args []string) int {
	opt, err := takeLogOptions(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "参数错误：%v\n\n", err)
		fmt.Fprint(os.Stderr, usageText)
		return 1
	}
	// 会产生写入的子命令默认落盘到本机日志目录，事后可按目录回溯；
	// 图形界面总会显式传入 --log-file，因此不会多出一份默认日志。
	if opt.path == "" && wantsLog(opt.rest) {
		if p, err := state.NewLogPath("cli", time.Now()); err == nil {
			opt.path = p
		}
	}
	stop, err := startLogTee(opt.path, opt.note, opt.merged)
	if err != nil {
		fmt.Fprintf(os.Stderr, "提示：日志文件不可用（%v），本次只输出到终端\n", err)
	} else if opt.path != "" && isTerminal(os.Stderr) {
		fmt.Fprintf(os.Stderr, "日志文件：%s\n", opt.path)
	}
	code := dispatch(opt.rest)
	if stop != nil {
		stop(code)
	}
	return code
}

// wantsLog 判断子命令是否默认写日志：只有会改动磁盘、事后可能排查的才需要。
// 界面传入 --log-file 时本函数不生效；__hold 是守护进程，内容已在父进程日志里。
func wantsLog(args []string) bool {
	if len(args) == 0 {
		return false
	}
	return args[0] == "sync" || args[0] == "repair"
}

// isTerminal 判断文件是否连着交互终端；日志路径提示只给人看，管道下不输出。
func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// dispatch 按子命令分派并返回退出码。
func dispatch(args []string) int {
	if len(args) < 1 {
		fmt.Fprint(os.Stderr, usageText)
		return 1
	}
	cmd := args[0]
	var err error
	switch cmd {
	case "repair":
		err = cmdRepair(args[1:])
	case "status":
		err = cmdStatus(args[1:])
	case "sync":
		err = cmdSync(args[1:])
	case "setup":
		err = cmdSetup(args[1:])
	case "verify":
		err = cmdVerify(args[1:])
	case "__hold":
		err = cmdHold(args[1:])
	case "version", "-v", "--version":
		fmt.Println("blocksync " + version.Version)
		return 0
	case "-h", "--help", "help":
		fmt.Print(usageText)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "未知子命令 %q\n\n", cmd)
		fmt.Fprint(os.Stderr, usageText)
		return 1
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		if errors.Is(err, mirror.ErrCancelled) || errors.Is(err, mirror.ErrAborted) {
			return 2
		}
		return 1
	}
	return 0
}

// logOptions 是本进程的日志去向：显式路径、文件头备注、两路是否已合并。
type logOptions struct {
	rest   []string
	path   string
	note   string
	merged bool
}

// takeLogOptions 取出全局选项 --log-file 与内部选项 --log-note、--log-merged。
// --log-note 由图形界面传入，在文件头记下选中的配置名等上下文；
// --log-merged 表示标准输出与标准错误指向同一个管道，写日志时合并成一路以保序。
func takeLogOptions(args []string) (opt logOptions, err error) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--log-file":
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				return opt, errors.New("--log-file 需要一个文件路径")
			}
			opt.path = args[i+1]
			i++
		case strings.HasPrefix(a, "--log-file="):
			opt.path = strings.TrimPrefix(a, "--log-file=")
			if opt.path == "" {
				return opt, errors.New("--log-file 需要一个文件路径")
			}
		case a == "--log-note":
			if i+1 >= len(args) {
				return opt, errors.New("--log-note 需要一段文本")
			}
			opt.note = args[i+1]
			i++
		case a == "--log-merged":
			opt.merged = true
		default:
			opt.rest = append(opt.rest, a)
		}
	}
	return opt, nil
}

// reorder 把选项移到位置参数之前，使 `blocksync sync A B --dry-run` 这种写法可用。
func reorder(args []string, takesValue map[string]bool) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if len(a) > 1 && a[0] == '-' {
			name, _, hasVal := strings.Cut(a, "=")
			trimmed := strings.TrimLeft(name, "-")
			flags = append(flags, a)
			if takesValue[trimmed] && !hasVal && i+1 < len(args) {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		pos = append(pos, a)
	}
	return append(flags, pos...)
}

func parseFlags(fs *flag.FlagSet, args []string, takesValue ...string) error {
	m := make(map[string]bool, len(takesValue))
	for _, v := range takesValue {
		m[v] = true
	}
	return fs.Parse(reorder(args, m))
}

// ---------- 本机配置与交互录入 ----------

var stdin = bufio.NewReader(os.Stdin)

func askLine(prompt, def string) (string, error) {
	if def != "" {
		fmt.Printf("%s [%s]: ", prompt, def)
	} else {
		fmt.Printf("%s: ", prompt)
	}
	line, err := stdin.ReadString('\n')
	line = strings.TrimSpace(line)
	line = strings.Trim(line, "\"")
	if err != nil && line == "" {
		fmt.Println()
		return "", errors.New("输入已结束，配置未完成")
	}
	if line == "" {
		line = def
	}
	return line, nil
}

func askYes(prompt string, def bool) bool {
	hint := "Y/n"
	if !def {
		hint = "y/N"
	}
	fmt.Printf("%s [%s]: ", prompt, hint)
	line, err := stdin.ReadString('\n')
	line = strings.ToLower(strings.TrimSpace(line))
	if err != nil && line == "" {
		fmt.Println()
		return def
	}
	if line == "" {
		return def
	}
	return line == "y" || line == "yes" || line == "是"
}

func askDir(prompt, def string, create bool) (string, error) {
	for {
		v, err := askLine(prompt, def)
		if err != nil {
			return "", err
		}
		if v == "" {
			fmt.Println("  不能为空，请重新输入")
			continue
		}
		abs, err := filepath.Abs(v)
		if err != nil {
			fmt.Printf("  路径无法解析：%v\n", err)
			continue
		}
		if st, err := os.Stat(abs); err == nil {
			if !st.IsDir() {
				fmt.Println("  该路径不是目录，请重新输入")
				continue
			}
			return abs, nil
		}
		if !create {
			fmt.Printf("  目录不存在：%s\n", abs)
			continue
		}
		if err := os.MkdirAll(abs, 0o755); err != nil {
			fmt.Printf("  无法创建目录：%v\n", err)
			continue
		}
		fmt.Printf("  已创建目录 %s\n", abs)
		return abs, nil
	}
}

// runSetup 交互录入并保存本机配置，返回最终配置。
func runSetup() (*state.Config, error) {
	cur, err := state.LoadConfig()
	if err != nil {
		fmt.Printf("（读取旧配置失败，将重新录入：%v）\n", err)
	}
	cfg := &state.Config{}
	if cur != nil {
		*cfg = *cur
	}

	fmt.Println()
	fmt.Println("===== blocksync 首次配置 =====")
	fmt.Println("提示：可以把文件夹直接拖到本窗口再回车，路径两侧的引号会自动去掉。")
	fmt.Println()

	local, err := askDir("源目录（要同步出去的文件夹）", cfg.SrcDir, false)
	if err != nil {
		return nil, err
	}
	carrier, err := askDir("移动硬盘同步目录（填盘符根目录即可，例如 E:\\）", cfg.DstDir, true)
	if err != nil {
		return nil, err
	}
	cfg.SrcDir, cfg.DstDir = local, carrier
	if err := state.SaveConfig(cfg); err != nil {
		return nil, err
	}
	p, _ := state.ConfigPath()
	fmt.Println()
	fmt.Printf("配置已保存：%s\n", p)
	fmt.Printf("  源目录      ：%s\n", cfg.SrcDir)
	fmt.Printf("  目标目录    ：%s\n", cfg.DstDir)

	if _, err := os.Stat(filepath.Join(state.Dir(cfg.SrcDir), "idx")); err != nil {
		fmt.Println()
		if askYes("该目录还没有索引，现在建立吗（只读扫描一遍，几分钟）", true) {
			fmt.Println()
			if err := cmdRepair([]string{cfg.SrcDir}); err != nil {
				return cfg, err
			}
		}
	}
	return cfg, nil
}

// loadConfigOrWarn 读取本机配置；失败时提示一行并返回 nil，调用方退回内置规则。
func loadConfigOrWarn() *state.Config {
	cfg, err := state.LoadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "提示：本机配置读取失败（%v），本次只用内置排除规则\n", err)
		return nil
	}
	return cfg
}

// loadExcludes 汇总排除规则：内置默认 → 目录对的界面配置。
// other 为同一次同步的另一侧目录；单目录命令传空串，按目录在配置里查找目录对。
func loadExcludes(local, other string) []string {
	ex := append([]string(nil), scan.DefaultExcludes...)
	cfg := loadConfigOrWarn()
	if cfg == nil {
		return ex
	}
	if other == "" {
		return append(ex, cfg.ExcludesForDir(local)...)
	}
	return append(ex, cfg.ExcludesFor(local, other)...)
}

// warnLegacyExcludes 提示旧版按目录存放的排除文件已停用；只检查存在性，不读取内容。
func warnLegacyExcludes(dir string) {
	p := filepath.Join(state.Dir(dir), "config.json")
	if _, err := os.Stat(p); err == nil {
		fmt.Fprintf(os.Stderr, "提示：%s 已停用，排除规则统一从本机配置读取\n", p)
	}
}

// ---------- repair ----------

// cmdRepair 按磁盘实际内容重建块索引，并清理已不存在文件的残留索引。
func cmdRepair(args []string) error {
	fs := flag.NewFlagSet("repair", flag.ContinueOnError)
	workers := fs.Int("workers", 0, "")
	lb := fs.Int64("lb", index.DefaultLBSize, "")
	sb := fs.Int64("sb", index.DefaultSBSize, "")
	if err := parseFlags(fs, args, "workers", "lb", "sb"); err != nil {
		return err
	}
	local := ""
	if fs.NArg() >= 1 {
		local = filepath.Clean(fs.Arg(0))
	} else {
		cfg, err := state.LoadConfig()
		if err != nil {
			return err
		}
		if cfg == nil || cfg.SrcDir == "" {
			if cfg, err = runSetup(); err != nil {
				return err
			}
		}
		local = cfg.SrcDir
	}
	if !scan.ValidateBlocks(*lb, *sb) {
		return fmt.Errorf("块大小非法：读取块 %d 必须大于细块 %d 且能被其整除", *lb, *sb)
	}
	if st, err := os.Stat(local); err != nil || !st.IsDir() {
		return fmt.Errorf("目录不存在: %s", local)
	}
	if _, err := os.Stat(state.Dir(local)); err != nil {
		if err := os.MkdirAll(state.Dir(local), 0o755); err != nil {
			return err
		}
	}
	store := index.NewStore(state.Dir(local))
	excludes := loadExcludes(local, "")
	files, err := scan.Walk(context.Background(), local, excludes)
	if err != nil {
		return fmt.Errorf("扫描目录失败: %w", err)
	}
	w := scan.WorkersFor(local, *workers)

	var total uint64
	for i, f := range files {
		abs := filepath.Join(local, filepath.FromSlash(f.Rel))
		fmt.Fprintf(os.Stderr, "[%d/%d] 建立索引 %s (%s)\n", i+1, len(files), f.Rel, scan.FormatSize(uint64(f.Size)))
		res, err := scan.ScanFull(context.Background(), abs, *lb, *sb, w)
		if err != nil {
			return fmt.Errorf("扫描 %s 失败: %w", f.Rel, err)
		}
		if err := store.Save(f.Rel, res.New); err != nil {
			return err
		}
		total += res.New.Size
	}
	// 清理磁盘上已不存在的旧索引
	disk := map[string]bool{}
	for _, f := range files {
		disk[f.Rel] = true
	}
	idxList, _ := store.List()
	for _, rel := range idxList {
		if !disk[rel] {
			_ = store.Delete(rel)
		}
	}

	fmt.Printf("完成：%d 个文件，共 %s\n", len(files), scan.FormatSize(total))
	return nil
}

// ---------- sync ----------

// inputLine 是标准输入的一行及其读取错误。
type inputLine struct {
	text string
	err  error
}

// startInput 启动唯一的 stdin 读取协程：cancel 行触发取消，其余行送入 answers 供确认流程读取。
func startInput(ctx context.Context, cancel context.CancelFunc) <-chan inputLine {
	answers := make(chan inputLine, 8)
	go func() {
		defer close(answers)
		for {
			s, err := stdin.ReadString('\n')
			if err == nil && strings.EqualFold(strings.TrimSpace(s), "cancel") {
				cancel()
				continue
			}
			select {
			case answers <- inputLine{s, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return answers
}

// askPlan 在实际写入前展示路径与计划并要求确认；非交互输入按取消处理。
// 两个路径与各自角色每次都摆出来让人核对，数据丢失的原因等明细只进日志文件。
func askPlan(ctx context.Context, answers <-chan inputLine, p mirror.Plan) (bool, error) {
	fmt.Printf("\n输入目录（只读）：%s\n输出目录（镜像覆盖）：%s\n", p.Source, p.Target)
	fmt.Print(p.Summary())
	if logDetail != nil {
		_, _ = io.WriteString(logDetail, p.Details())
	}
	fmt.Println(mirror.ConfirmMarker + "。")
	fmt.Print("确认继续？[y/N]: ")
	var line string
	var err error
	select {
	case in, ok := <-answers:
		if ok {
			line, err = in.text, in.err
		} else {
			err = io.EOF
		}
	case <-ctx.Done():
		return false, ctx.Err()
	}
	line = strings.ToLower(strings.TrimSpace(line))
	// 非终端输入不会回显回车，补一个换行，避免后续输出与提示行挤在一起
	if st, e := os.Stdin.Stat(); e == nil && st.Mode()&os.ModeCharDevice == 0 {
		fmt.Println()
	}
	if err != nil && line == "" {
		return false, errors.New("未获得确认：当前不是交互终端，确认无误后请加 --yes")
	}
	return line == "y" || line == "yes" || line == "是", nil
}

func cmdSync(args []string) error {
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	dry := fs.Bool("dry-run", false, "测试比对：只报告，不写任何文件")
	quiet := fs.Bool("quiet", false, "不输出逐文件进度")
	yes := fs.Bool("yes", false, "跳过首次同步与删除前的确认")
	allowMassDelete := fs.Bool("allow-mass-delete", false, "允许一次删除超过安全上限的文件数")
	workers := fs.Int("workers", 0, "")
	lb := fs.Int64("lb", index.DefaultLBSize, "")
	sb := fs.Int64("sb", index.DefaultSBSize, "")
	expectSrc := fs.String("expect-src", "", "")
	expectDst := fs.String("expect-dst", "", "")
	if err := parseFlags(fs, args, "workers", "lb", "sb", "expect-src", "expect-dst"); err != nil {
		return err
	}

	if fs.NArg() != 2 {
		return errors.New("用法: blocksync sync <输入目录> <输出目录>")
	}
	src := filepath.Clean(fs.Arg(0))
	dst := filepath.Clean(fs.Arg(1))

	// 两侧目录必须已存在：加锁会在目录下建 .blocksync，晚于此处校验就会把写错的路径造出来，
	// 随后扫描到空源目录，按镜像语义把目标清空。
	for _, p := range []string{src, dst} {
		st, err := os.Stat(p)
		if err != nil || !st.IsDir() {
			return fmt.Errorf("目录不存在: %s", p)
		}
	}

	if err := mirror.CheckRoots(src, dst); err != nil {
		return err
	}
	// 取消通道：stdin 收到 cancel 行或进程收到中断信号时取消本次运行。
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	answers := startInput(ctx, cancel)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)
	go func() {
		select {
		case <-sigCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	warnLegacyExcludes(src)

	if !*quiet {
		fmt.Printf("输入：%s\n输出：%s\n", src, dst)
	}
	// 只读占用要在写入前完成：先锁住输入侧，再开始同步
	if !*dry {
		h, err := startHold(src)
		if err != nil {
			return err
		}
		defer h.stop()
	}
	progress := os.Stderr
	if *quiet {
		progress = nil
	}
	var confirm func(mirror.Plan) (bool, error)
	if !*yes {
		confirm = func(p mirror.Plan) (bool, error) { return askPlan(ctx, answers, p) }
	}
	// 写入前的路径确认：无论谁启动、无论是否首次或含删除，每次真实写入都确认
	confirmAlways := !*dry
	start := time.Now()
	rep, err := mirror.Run(mirror.Options{
		Ctx:             ctx,
		Source:          src,
		Target:          dst,
		LB:              *lb,
		SB:              *sb,
		Workers:         *workers,
		DryRun:          *dry,
		Excludes:        loadExcludes(src, dst),
		Out:             progress,
		AllowMassDelete: *allowMassDelete,
		Confirm:         confirm,
		ConfirmAlways:   confirmAlways,
		ExpectSrc:       *expectSrc,
		ExpectDst:       *expectDst,
		Protected:       []string{src},
	})
	if err != nil {
		return err
	}
	elapsed := time.Since(start).Truncate(time.Second)
	if len(rep.Skipped) > 0 {
		fmt.Printf("按排除规则跳过 %d 项：%s\n", len(rep.Skipped), skippedLine(rep.Skipped))
	}
	if rep.FilesChanged == 0 && rep.FilesDeleted == 0 {
		if *dry {
			fmt.Printf("测试比对：%d 个文件均无变化，未改动任何数据，耗时 %s\n", rep.FilesScanned, elapsed)
		} else {
			fmt.Printf("已是最新：%d 个文件均无变化，耗时 %s\n", rep.FilesScanned, elapsed)
		}
		return nil
	}
	if *dry {
		fmt.Printf("\n完成（测试比对）：扫描 %d 个，改动 %d 个，删除 %d 个；读取 %s，预计需写入 %s（未改动任何数据），耗时 %s\n",
			rep.FilesScanned, rep.FilesChanged, rep.FilesDeleted,
			scan.FormatSize(rep.BytesRead), scan.FormatSize(rep.BytesWritten), elapsed)
		return nil
	}
	fmt.Printf("\n完成：扫描 %d 个，改动 %d 个，删除 %d 个；读取 %s，写入 %s，耗时 %s\n",
		rep.FilesScanned, rep.FilesChanged, rep.FilesDeleted,
		scan.FormatSize(rep.BytesRead), scan.FormatSize(rep.BytesWritten), elapsed)
	return nil
}

// ---------- 只读占用守护进程 ----------

// holdProc 是守护进程的句柄；关闭 stdin 即通知它释放占用。
type holdProc struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
}

// startHold 把 dir 里的数据文件只读占用起来，占用完成后才返回。
// 占用由独立进程持有，同步进程本身即使逻辑出错也无法解开。
func startHold(dir string) (*holdProc, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("无法定位自身可执行文件，未做只读保护: %w", err)
	}
	cmd := exec.Command(exe, "__hold", dir)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("无法启动只读保护进程: %w", err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		_ = stdin.Close()
		_ = cmd.Wait()
		return nil, fmt.Errorf("只读保护未就绪: %w", err)
	}
	f := strings.Fields(line)
	if len(f) != 3 || f[0] != "ready" {
		_ = stdin.Close()
		_ = cmd.Wait()
		return nil, fmt.Errorf("只读保护返回了意外输出: %s", strings.TrimSpace(line))
	}
	if n, _ := strconv.Atoi(f[2]); n > 0 {
		fmt.Fprintf(os.Stderr, "提示：%d 个文件正被其他程序占用，未能加只读保护\n", n)
	}
	return &holdProc{cmd: cmd, stdin: stdin}, nil
}

// stop 结束占用并回收子进程。
func (h *holdProc) stop() {
	_ = h.stdin.Close()
	_ = h.cmd.Wait()
}

// cmdHold 是守护进程入口：只读占用目录，等父进程关闭管道后释放。
func cmdHold(args []string) error {
	if len(args) != 1 {
		return errors.New("用法: blocksync __hold <目录>")
	}
	dir := filepath.Clean(args[0])
	// 目录不存在时不做占用，交给后面的参数校验给出准确提示
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		fmt.Println("ready 0 0")
		_, _ = io.Copy(io.Discard, os.Stdin)
		return nil
	}
	held, skipped, err := mirror.Hold(dir)
	if err != nil {
		return err
	}
	fmt.Printf("ready %d %d\n", held, skipped)
	_, _ = io.Copy(io.Discard, os.Stdin)
	mirror.Release()
	return nil
}

// ---------- setup ----------

// skippedLine 把被跳过的条目拼成一行，最多列出 6 项。
func skippedLine(list []string) string {
	const max = 6
	names := list
	if len(names) > max {
		names = names[:max]
	}
	out := strings.Join(names, "、")
	if len(list) > max {
		out += " …"
	}
	return out
}

func cmdSetup(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	show := fs.Bool("show", false, "")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *show {
		cfg, err := state.LoadConfig()
		if err != nil {
			return err
		}
		if cfg == nil {
			return errors.New("本机尚未配置，请直接运行 blocksync setup")
		}
		p, _ := state.ConfigPath()
		fmt.Printf("配置文件  : %s\n", p)
		fmt.Printf("源目录    : %s\n", cfg.SrcDir)
		fmt.Printf("目标目录  : %s\n", cfg.DstDir)
		return nil
	}
	_, err := runSetup()
	return err
}

// ---------- status ----------

// cmdStatus 输出目录的索引覆盖情况，供确认索引是否完整。
func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	local := ""
	if fs.NArg() >= 1 {
		local = filepath.Clean(fs.Arg(0))
	} else {
		cfg, err := state.LoadConfig()
		if err != nil {
			return err
		}
		if cfg == nil || cfg.SrcDir == "" {
			return errors.New("本机尚未配置，请直接运行 blocksync setup")
		}
		local = cfg.SrcDir
	}
	if st, err := os.Stat(local); err != nil || !st.IsDir() {
		return fmt.Errorf("目录不存在: %s", local)
	}
	store := index.NewStore(state.Dir(local))
	list, _ := store.List()
	var indexed uint64
	for _, rel := range list {
		if size, err := store.Size(rel); err == nil {
			indexed += size
		}
	}
	fmt.Printf("目录      : %s\n", local)
	fmt.Printf("索引文件  : %d 个，覆盖 %s\n", len(list), scan.FormatSize(indexed))
	return nil
}

// ---------- verify ----------

func cmdVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	workers := fs.Int("workers", 0, "")
	quiet := fs.Bool("quiet", false, "")
	if err := parseFlags(fs, args, "workers"); err != nil {
		return err
	}
	if fs.NArg() >= 1 {
		local := filepath.Clean(fs.Arg(0))
		return verifyDir(local, *workers, *quiet)
	}
	cfg, err := state.LoadConfig()
	if err != nil {
		return err
	}
	if cfg == nil || cfg.SrcDir == "" {
		return errors.New("本机尚未配置，请先运行 blocksync setup")
	}
	return verifyDir(cfg.SrcDir, *workers, *quiet)
}

func verifyDir(local string, workers int, quiet bool) error {
	store := index.NewStore(state.Dir(local))
	excludes := loadExcludes(local, "")
	files, err := scan.Walk(context.Background(), local, excludes)
	if err != nil {
		return fmt.Errorf("扫描目录失败: %w", err)
	}
	w := scan.WorkersFor(local, workers)
	disk := map[string]bool{}
	bad := 0
	for i, f := range files {
		disk[f.Rel] = true
		abs := filepath.Join(local, filepath.FromSlash(f.Rel))
		fmt.Fprintf(os.Stderr, "[%d/%d] 校验 %s\n", i+1, len(files), f.Rel)
		old, err := store.Load(f.Rel)
		if err != nil {
			fmt.Printf("索引损坏  %s: %v\n", f.Rel, err)
			bad++
			continue
		}
		if old == nil {
			fmt.Printf("缺少索引  %s\n", f.Rel)
			bad++
			continue
		}
		res, err := scan.ScanFull(context.Background(), abs, int64(old.LB), int64(old.SB), w)
		if err != nil {
			fmt.Printf("无法读取  %s: %v\n", f.Rel, err)
			bad++
			continue
		}
		switch d := scan.Compare(res.New, old); {
		case d < 0:
			fmt.Printf("内容不符  %s（文件长度与索引记录不同）\n", f.Rel)
			bad++
		case d > 0:
			fmt.Printf("内容不符  %s（%d 个细块不一致）\n", f.Rel, d)
			bad++
		}
	}
	idxList, _ := store.List()
	for _, rel := range idxList {
		// 被排除规则跳过的文件没有索引是正常的，不算残留
		if scan.Excluded(rel, excludes) {
			continue
		}
		if !disk[rel] {
			fmt.Printf("多余索引  %s\n", rel)
			bad++
		}
	}
	if bad == 0 {
		fmt.Printf("校验通过：%d 个文件与索引一致\n", len(files))
		return nil
	}
	return fmt.Errorf("发现 %d 处不一致：该目录若是同步输出侧，请从输入侧重新同步修复；确认磁盘内容才是最新时，再执行 blocksync repair 重建索引", bad)
}

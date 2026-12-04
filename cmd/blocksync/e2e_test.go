package main

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"blocksync/internal/mirror"
	"blocksync/internal/state"
)

var bin string

func TestMain(m *testing.M) {
	// 子进程默认落盘日志，统一指到临时目录，避免污染真实用户日志目录
	base, err := os.MkdirTemp("", "blocksync-local-")
	if err != nil {
		panic(err)
	}
	os.Setenv("LOCALAPPDATA", base)

	dir, err := os.MkdirTemp("", "blocksync-bin-")
	if err != nil {
		panic(err)
	}
	bin = filepath.Join(dir, "blocksync.exe")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "构建测试二进制失败: %v\n", err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.RemoveAll(base)
	os.Exit(code)
}

func run(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command(bin, args...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	if err != nil {
		t.Fatalf("blocksync %s 失败: %v\n%s", strings.Join(args, " "), err, buf.String())
	}
	return buf.String()
}

func runExpectFail(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command(bin, args...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err == nil {
		t.Fatalf("blocksync %s 本应失败但成功了\n%s", strings.Join(args, " "), buf.String())
	}
	return buf.String()
}

func rnd(n int, seed int64) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

func writeFile(t *testing.T, p string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// readTree 读取目录内容（忽略 .blocksync），用于内容快照与比较。
func readTree(t *testing.T, root string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if rel == "." || rel == ".blocksync" || strings.HasPrefix(rel, ".blocksync"+string(filepath.Separator)) {
			if info.IsDir() && rel != "." {
				return filepath.SkipDir
			}
			return nil
		}
		if info.IsDir() {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = b
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// assertTreesEqual 比较两个目录的文件内容（忽略 .blocksync）。
func assertTreesEqual(t *testing.T, a, b string) {
	t.Helper()
	ta, tb := readTree(t, a), readTree(t, b)
	if len(ta) != len(tb) {
		t.Fatalf("文件数量不同: %d vs %d\nA=%v\nB=%v", len(ta), len(tb), keys(ta), keys(tb))
	}
	for k, va := range ta {
		vb, ok := tb[k]
		if !ok {
			t.Fatalf("B 缺少文件 %s", k)
		}
		if !bytes.Equal(va, vb) {
			t.Fatalf("文件内容不同: %s", k)
		}
	}
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

const (
	testLBArg = "--lb=65536"
	testSBArg = "--sb=4096"
)

func setup(t *testing.T) (root, a, b string) {
	t.Helper()
	root = t.TempDir()
	a = filepath.Join(root, "siteA", "vm")
	b = filepath.Join(root, "siteB", "vm")
	for _, d := range []string{a, b} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return
}

func TestEndToEndRoundTrip(t *testing.T) {
	_, a, b := setup(t)

	writeFile(t, filepath.Join(a, "disk-s001.vmdk"), rnd(1536*1024, 1))
	writeFile(t, filepath.Join(a, "disk-s002.vmdk"), rnd(700*1024, 2))
	writeFile(t, filepath.Join(a, "vm.vmx"), []byte("config.version = \"8\"\ndisplayName = \"dev\"\n"))

	run(t, "sync", a, b, "--yes", testLBArg, testSBArg)
	assertTreesEqual(t, a, b)

	// 做几处小改动
	p1 := filepath.Join(a, "disk-s001.vmdk")
	d, _ := os.ReadFile(p1)
	d[1000] ^= 0xFF
	d[800000] ^= 0x0F
	writeFile(t, p1, d)

	p2 := filepath.Join(a, "disk-s002.vmdk")
	d2, _ := os.ReadFile(p2)
	writeFile(t, p2, append(d2, []byte("appended-tail")...))

	writeFile(t, filepath.Join(a, "vm.vmx"), []byte("config.version = \"8\"\ndisplayName = \"dev-2\"\n"))

	// 测试比对不应改动任何数据文件
	before := readTree(t, b)
	out := run(t, "sync", a, b, "--dry-run", "--yes", testLBArg, testSBArg)
	if !strings.Contains(out, "测试比对") {
		t.Fatalf("应输出测试比对结果，实际:\n%s", out)
	}
	after := readTree(t, b)
	if len(before) != len(after) {
		t.Fatalf("测试比对改动了文件数量: %d -> %d", len(before), len(after))
	}
	for k, v := range before {
		if !bytes.Equal(v, after[k]) {
			t.Fatalf("测试比对改动了文件: %s", k)
		}
	}

	run(t, "sync", a, b, "--yes", "--verify", testLBArg, testSBArg)
	assertTreesEqual(t, a, b)

	if out := run(t, "verify", b); !strings.Contains(out, "校验通过") {
		t.Fatalf("verify 应通过，实际:\n%s", out)
	}
}

func TestEndToEndDelete(t *testing.T) {
	_, a, b := setup(t)
	writeFile(t, filepath.Join(a, "keep.vmdk"), rnd(200*1024, 3))
	writeFile(t, filepath.Join(a, "drop.vmdk"), rnd(200*1024, 4))
	run(t, "sync", a, b, "--yes", testLBArg, testSBArg)

	if err := os.Remove(filepath.Join(a, "drop.vmdk")); err != nil {
		t.Fatal(err)
	}
	run(t, "sync", a, b, "--yes", testLBArg, testSBArg)

	if _, err := os.Stat(filepath.Join(b, "drop.vmdk")); !os.IsNotExist(err) {
		t.Fatal("删除未同步到对端")
	}
	assertTreesEqual(t, a, b)
}

// .lck 目录按普通内容同步，默认排除不包含它。
func TestEndToEndLckSynced(t *testing.T) {
	_, a, b := setup(t)
	writeFile(t, filepath.Join(a, "disk.vmdk"), rnd(64*1024, 7))

	if err := os.MkdirAll(filepath.Join(a, "disk.vmdk.lck"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(a, "disk.vmdk.lck", "disk.lck"), []byte("lock"))

	run(t, "sync", a, b, "--yes", testLBArg, testSBArg)
	if got, err := os.ReadFile(filepath.Join(b, "disk.vmdk.lck", "disk.lck")); err != nil || string(got) != "lock" {
		t.Fatalf(".lck 目录应随内容同步，实际 err=%v 内容=%q", err, got)
	}
	if got, _ := os.ReadFile(filepath.Join(b, "disk.vmdk")); !bytes.Equal(got, rnd(64*1024, 7)) {
		t.Fatal("数据文件内容不正确")
	}
}

// 未预先跑 repair 时，sync 应能自行建立索引并完成首次同步。
func TestEndToEndWithoutRepair(t *testing.T) {
	_, a, b := setup(t)
	writeFile(t, filepath.Join(a, "disk.vmdk"), rnd(300*1024, 31))
	writeFile(t, filepath.Join(a, "vm.vmx"), []byte("a = 1\n"))

	run(t, "sync", a, b, "--yes", testLBArg, testSBArg)
	assertTreesEqual(t, a, b)
}

func TestVerifyDetectsAndRepairFixes(t *testing.T) {
	_, a, _ := setup(t)
	p := filepath.Join(a, "disk.vmdk")
	orig := rnd(256*1024, 41)
	writeFile(t, p, orig)
	run(t, "repair", a, testLBArg, testSBArg)

	if out := run(t, "verify", a); !strings.Contains(out, "校验通过") {
		t.Fatalf("初始校验应通过:\n%s", out)
	}

	d := append([]byte(nil), orig...)
	d[12345] ^= 0xFF
	writeFile(t, p, d)

	out := runExpectFail(t, "verify", a)
	if !strings.Contains(out, "内容不符") {
		t.Fatalf("应报告内容不符:\n%s", out)
	}

	run(t, "repair", a, testLBArg, testSBArg)
	if out := run(t, "verify", a); !strings.Contains(out, "校验通过") {
		t.Fatalf("repair 后校验应通过:\n%s", out)
	}
}

func TestEndToEndRandomRounds(t *testing.T) {
	_, a, b := setup(t)
	names := []string{"disk-s001.vmdk", "disk-s002.vmdk", "disk-s003.vmdk", "vm.vmx", "extra.cfg"}
	for i, n := range names {
		writeFile(t, filepath.Join(a, n), rnd(80000+i*61000, int64(100+i)))
	}
	run(t, "sync", a, b, "--yes", testLBArg, testSBArg)
	assertTreesEqual(t, a, b)

	rng := rand.New(rand.NewSource(2024))
	for round := 0; round < 20; round++ {
		for _, n := range names {
			p := filepath.Join(a, n)
			d, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			if len(d) == 0 {
				continue
			}
			switch rng.Intn(6) {
			case 0:
				d[rng.Intn(len(d))] ^= byte(1 + rng.Intn(255))
			case 1:
				off := rng.Intn(len(d))
				end := off + rng.Intn(3000)
				if end > len(d) {
					end = len(d)
				}
				copy(d[off:end], rnd(end-off, int64(round*len(names)+len(n))))
			case 2:
				d = append(d, rnd(rng.Intn(9000), int64(round))...)
			case 3:
				if len(d) > 20000 {
					d = d[:len(d)-rng.Intn(9000)]
				}
			case 4:
				writeFile(t, p, rnd(len(d), int64(round)+99))
				continue
			default:
				continue
			}
			writeFile(t, p, d)
		}

		run(t, "sync", a, b, "--yes", "--verify", testLBArg, testSBArg)
		assertTreesEqual(t, a, b)
	}
}

// 目录对排除列表：两侧同时生效，被排除的文件不复制、目标侧已有的同名文件不删除。
func TestEndToEndPairExcludes(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	_, a, b := setup(t)
	writeFile(t, filepath.Join(a, "keep.txt"), []byte("keep"))
	writeFile(t, filepath.Join(a, "cache.tmp"), []byte("source-excluded"))
	writeFile(t, filepath.Join(a, "sub", "cache.tmp"), []byte("source-excluded"))
	writeFile(t, filepath.Join(b, "cache.tmp"), []byte("target-kept"))
	writeFile(t, filepath.Join(b, "stale.tmp"), []byte("target-kept"))

	cfg := &state.Config{}
	cfg.SetExcludes(a, b, []string{"*.tmp"})
	if err := state.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	run(t, "sync", a, b, testLBArg, testSBArg, "--yes")

	if got, _ := os.ReadFile(filepath.Join(b, "keep.txt")); string(got) != "keep" {
		t.Fatalf("普通文件未同步: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(b, "cache.tmp")); string(got) != "target-kept" {
		t.Fatalf("被排除文件被覆盖: %q", got)
	}
	if _, err := os.Stat(filepath.Join(b, "stale.tmp")); err != nil {
		t.Fatal("被排除的目标文件不应被删除")
	}
	if _, err := os.Stat(filepath.Join(b, "sub", "cache.tmp")); !os.IsNotExist(err) {
		t.Fatal("被排除的子目录文件不应被复制")
	}
}

// 目录对排除规则必须在 sync/verify/repair 中一致：sync 不建被排除文件的索引，
// verify 也不应因此报缺失，否则给出的 repair 修法会被下一次 sync 撤销。
func TestPairExcludesConsistentAcrossCommands(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	_, a, b := setup(t)
	writeFile(t, filepath.Join(a, "keep.txt"), []byte("keep"))
	writeFile(t, filepath.Join(a, "cache.tmp"), []byte("cached"))

	cfg := &state.Config{SrcDir: a, DstDir: b}
	cfg.SetExcludes(a, b, []string{"*.tmp"})
	if err := state.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	run(t, "sync", a, b, "--yes", testLBArg, testSBArg)
	if out := run(t, "verify", a); !strings.Contains(out, "校验通过") {
		t.Fatalf("配置了排除规则时 verify 应通过，实际:\n%s", out)
	}

	run(t, "repair", a, testLBArg, testSBArg)
	run(t, "sync", a, b, "--yes", testLBArg, testSBArg)
	if out := run(t, "verify", a); !strings.Contains(out, "校验通过") {
		t.Fatalf("repair 后再同步，verify 仍应通过，实际:\n%s", out)
	}
}

// 新加排除规则后、尚未再同步时，被排除文件残留的索引不应被当成「多余索引」。
func TestVerifyIgnoresIndexesOfExcludedFiles(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	_, a, b := setup(t)
	writeFile(t, filepath.Join(a, "keep.txt"), []byte("keep"))
	writeFile(t, filepath.Join(a, "cache.tmp"), []byte("cached"))

	// 先用无排除规则的配置建立索引（cache.tmp 也会建）
	run(t, "sync", a, b, "--yes", testLBArg, testSBArg)

	cfg := &state.Config{SrcDir: a, DstDir: b}
	cfg.SetExcludes(a, b, []string{"*.tmp"})
	if err := state.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	if out := run(t, "verify", a); !strings.Contains(out, "校验通过") {
		t.Fatalf("被排除文件的残留索引不应算多余索引，实际:\n%s", out)
	}
}

// 界面依赖的输出契约：确认标记行与汇总行必须能被共享常量/正则识别。
func TestGUIContract(t *testing.T) {
	_, a, b := setup(t)
	writeFile(t, filepath.Join(a, "disk.vmdk"), rnd(120*1024, 51))

	// 首次同步停在确认；无交互输入时退出码非零，标记行必须已经打印
	out := runExpectFail(t, "sync", a, b, testLBArg, testSBArg)
	if !strings.Contains(out, mirror.ConfirmMarker) {
		t.Fatalf("首次同步应打印确认标记行 %q，实际:\n%s", mirror.ConfirmMarker, out)
	}

	out = run(t, "sync", a, b, "--yes", testLBArg, testSBArg)
	m := mirror.ResultPattern.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("汇总行应能被 ResultPattern 解析，实际:\n%s", out)
	}
	if m[2] != "1" || m[3] != "1" || m[4] != "0" {
		t.Fatalf("汇总行统计不符：扫描 %s 改动 %s 删除 %s\n%s", m[2], m[3], m[4], out)
	}
	if p := mirror.ProgressPattern.FindStringSubmatch(out); p == nil || p[1] != "1" || p[2] != "1" {
		t.Fatalf("进度行应能被 ProgressPattern 解析，实际:\n%s", out)
	}
}

func TestSyncRequiresTwoPaths(t *testing.T) {
	_, a, b := setup(t)
	runExpectFail(t, "sync", "--yes")
	runExpectFail(t, "sync", a, "--yes")
	runExpectFail(t, "sync", a, b, filepath.Join(a, "extra"), "--yes")
}

func TestLegacyDirExcludesIgnored(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	_, a, b := setup(t)
	writeFile(t, filepath.Join(a, "keep.txt"), []byte("keep"))
	writeFile(t, filepath.Join(a, "legacy.txt"), []byte("legacy"))
	writeFile(t, filepath.Join(a, ".blocksync", "config.json"), []byte(`{"excludes":["legacy.txt"]}`))

	run(t, "sync", a, b, testLBArg, testSBArg, "--yes")
	if _, err := os.Stat(filepath.Join(b, "legacy.txt")); err != nil {
		t.Fatal("旧的按目录排除文件应已停用，文件应被同步")
	}
}

// --log-file 必须同时收录标准输出与标准错误，并在结尾记录退出码。
func TestLogFileCapturesBothStreams(t *testing.T) {
	dir := t.TempDir()
	failLog := filepath.Join(dir, "nested", "fail.log")
	runExpectFail(t, "sync", filepath.Join(dir, "no-src"), filepath.Join(dir, "no-dst"), "--log-file", failLog)

	data, err := os.ReadFile(failLog)
	if err != nil {
		t.Fatalf("失败运行的日志文件未生成: %v", err)
	}
	got := string(data)
	if !strings.Contains(got, "错误:") {
		t.Fatalf("日志文件应包含标准错误里的错误行，实际内容:\n%s", got)
	}
	if !strings.Contains(got, "===== 结束：退出码 1 =====") {
		t.Fatalf("日志文件应记录退出码，实际内容:\n%s", got)
	}

	okLog := filepath.Join(dir, "ok.log")
	run(t, "version", "--log-file", okLog)
	data, err = os.ReadFile(okLog)
	if err != nil {
		t.Fatalf("成功运行的日志文件未生成: %v", err)
	}
	if !strings.Contains(string(data), "blocksync ") {
		t.Fatalf("日志文件应包含标准输出里的版本行，实际内容:\n%s", data)
	}
}

// 未给 --log-file 时，sync 自动在本机日志目录留下记录；version 之类不应产生文件。
func TestDefaultLogFileForSync(t *testing.T) {
	base := t.TempDir()
	t.Setenv("LOCALAPPDATA", base)
	logDir := filepath.Join(base, "blocksync", "logs")

	_, a, b := setup(t)
	writeFile(t, filepath.Join(a, "a.txt"), []byte("alpha"))
	out := run(t, "sync", a, b, "--yes", testLBArg, testSBArg)
	if strings.Contains(out, "logs") {
		t.Fatalf("非交互输出不应提示日志路径:\n%s", out)
	}

	ents, err := os.ReadDir(logDir)
	if err != nil {
		t.Fatalf("默认日志目录未建立: %v", err)
	}
	var cliLogs []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "cli-") {
			cliLogs = append(cliLogs, e.Name())
		}
	}
	if len(cliLogs) != 1 {
		t.Fatalf("一次 sync 应恰好产生一个 cli 日志，实际 %v", cliLogs)
	}
	data, err := os.ReadFile(filepath.Join(logDir, cliLogs[0]))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); !strings.Contains(got, "完成：扫描 1 个，改动 1 个") {
		t.Fatalf("日志文件应含终端上的汇总行原文:\n%s", got)
	}

	before := len(cliLogs)
	run(t, "version")
	ents, err = os.ReadDir(logDir)
	if err != nil {
		t.Fatal(err)
	}
	after := 0
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "cli-") {
			after++
		}
	}
	if after != before {
		t.Fatalf("version 不应产生日志文件，实际从 %d 变成 %d", before, after)
	}
}

// 计划明细只写日志文件：屏幕上看不到截短/覆盖的原因，文件里有。
func TestPlanDetailsOnlyInLogFile(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	_, a, b := setup(t)

	writeFile(t, filepath.Join(a, "v.vmdk"), rnd(8*1024, 91))
	run(t, "sync", a, b, "--yes", testLBArg, testSBArg)
	// 目标端被写长，本轮会被截短
	writeFile(t, filepath.Join(b, "v.vmdk"), rnd(24*1024, 92))

	logPath := filepath.Join(t.TempDir(), "plan.log")
	out := runExpectFail(t, "sync", a, b, testLBArg, testSBArg, "--log-file", logPath)
	if strings.Contains(out, "会被丢弃") {
		t.Fatalf("截短原因不应上屏:\n%s", out)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); !strings.Contains(got, "原因：1 个文件目标端更长") {
		t.Fatalf("日志文件应含截短原因:\n%s", got)
	}
}

// 回归：目标端同名文件更新时（同长度）镜像会整片覆盖，必须停下等确认，
// 且取消后目标数据一个字节都不能被改动。
func TestStaleSourceOverNewerTargetRequiresConfirm(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	_, a, b := setup(t)

	writeFile(t, filepath.Join(a, "vmware.log"), rnd(40*1024, 71))
	run(t, "sync", a, b, "--yes", testLBArg, testSBArg)

	// 目标端被外部更新（同长度、新 mtime），源端保持旧内容
	newer := rnd(40*1024, 72)
	writeFile(t, filepath.Join(b, "vmware.log"), newer)
	future := time.Now().Add(2 * time.Hour)
	if err := os.Chtimes(filepath.Join(b, "vmware.log"), future, future); err != nil {
		t.Fatal(err)
	}

	// 无交互输入：必须停在确认，退出码非零
	out := runExpectFail(t, "sync", a, b, testLBArg, testSBArg)
	if !strings.Contains(out, mirror.ConfirmMarker) {
		t.Fatalf("目标更新时应要求确认，实际:\n%s", out)
	}
	if !strings.Contains(out, "预计变更 1 个文件") {
		t.Fatalf("摘要应把目标被外部改动计入变更，实际:\n%s", out)
	}
	// 取消后目标内容必须原样保留
	if got, err := os.ReadFile(filepath.Join(b, "vmware.log")); err != nil || !bytes.Equal(got, newer) {
		t.Fatalf("取消后目标不应被改动: err=%v", err)
	}
}

// 回归：目标端更长时截短同样必须确认，取消后目标长度与内容都不变。
func TestTargetTruncationRequiresConfirm(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	_, a, b := setup(t)

	writeFile(t, filepath.Join(a, "disk.vmdk"), rnd(20*1024, 81))
	run(t, "sync", a, b, "--yes", testLBArg, testSBArg)

	grown := rnd(60*1024, 82)
	writeFile(t, filepath.Join(b, "disk.vmdk"), grown)
	future := time.Now().Add(2 * time.Hour)
	if err := os.Chtimes(filepath.Join(b, "disk.vmdk"), future, future); err != nil {
		t.Fatal(err)
	}

	out := runExpectFail(t, "sync", a, b, testLBArg, testSBArg)
	if !strings.Contains(out, "预计变更 1 个文件：disk.vmdk") {
		t.Fatalf("摘要应把截短列入变更并列出文件名，实际:\n%s", out)
	}
	if strings.Contains(out, "会被丢弃") {
		t.Fatalf("截短原因只应写日志文件，不应上屏，实际:\n%s", out)
	}
	if got, err := os.ReadFile(filepath.Join(b, "disk.vmdk")); err != nil || !bytes.Equal(got, grown) {
		t.Fatalf("取消后目标不应被截断: err=%v len=%d", err, len(got))
	}
}

// 确认后以源端为准：目标被覆盖并被截到源长度，这是镜像语义的既定行为。
func TestConfirmThenOverwriteFollowsMirrorSemantics(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	_, a, b := setup(t)

	writeFile(t, filepath.Join(a, "disk.vmdk"), rnd(20*1024, 91))
	run(t, "sync", a, b, "--yes", testLBArg, testSBArg)
	writeFile(t, filepath.Join(b, "disk.vmdk"), rnd(60*1024, 92))
	future := time.Now().Add(2 * time.Hour)
	if err := os.Chtimes(filepath.Join(b, "disk.vmdk"), future, future); err != nil {
		t.Fatal(err)
	}

	// 确认通过
	cmd := exec.Command(bin, "sync", a, b, testLBArg, testSBArg)
	cmd.Stdin = strings.NewReader("y\n")
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		t.Fatalf("确认后应继续执行: %v\n%s", err, buf.String())
	}
	assertTreesEqual(t, a, b)
}

// 回归：目标被外部改动、但 mtime 比源更旧（保时间戳工具造成的状态）时，
// 覆盖目标必须先确认，取消后目标不得被改写。
func TestOverwriteTargetWithOlderMtimeRequiresConfirm(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	_, a, b := setup(t)

	writeFile(t, filepath.Join(a, "a.bin"), rnd(40000, 101))
	run(t, "sync", a, b, "--yes", testLBArg, testSBArg)

	newerContent := rnd(40000, 102)
	writeFile(t, filepath.Join(b, "a.bin"), newerContent)
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(b, "a.bin"), old, old); err != nil {
		t.Fatal(err)
	}

	out := runExpectFail(t, "sync", a, b, testLBArg, testSBArg)
	if !strings.Contains(out, "预计变更 1 个文件") {
		t.Fatalf("摘要应把目标被外部改动计入变更，实际:\n%s", out)
	}
	if got, err := os.ReadFile(filepath.Join(b, "a.bin")); err != nil || !bytes.Equal(got, newerContent) {
		t.Fatalf("取消后目标不应被改动: err=%v", err)
	}
}

// 回归：双向交替、每次都由更新的那一侧作源，不得产生任何确认打扰。
func TestPingPongStaysSilent(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	_, a, b := setup(t)

	for i := 0; i < 3; i++ {
		writeFile(t, filepath.Join(a, fmt.Sprintf("f%d.bin", i)), rnd(20000, int64(110+i)))
	}
	run(t, "sync", a, b, "--yes", testLBArg, testSBArg)

	for round := 0; round < 3; round++ {
		// 在 a 侧改，a -> b
		writeFile(t, filepath.Join(a, "f0.bin"), rnd(20000, int64(200+round)))
		out := run(t, "sync", a, b, testLBArg, testSBArg)
		if strings.Contains(out, mirror.ConfirmMarker) {
			t.Fatalf("第 %d 轮 a->b 不应要求确认:\n%s", round, out)
		}
		// 在 b 侧改，b -> a
		writeFile(t, filepath.Join(b, "f1.bin"), rnd(20000, int64(300+round)))
		out = run(t, "sync", b, a, testLBArg, testSBArg)
		if strings.Contains(out, mirror.ConfirmMarker) {
			t.Fatalf("第 %d 轮 b->a 不应要求确认:\n%s", round, out)
		}
	}
	assertTreesEqual(t, a, b)
}

// 界面声明的方向与参数相反时必须停在入口，目标目录不留任何痕迹。
func TestExpectDirectionMismatchStopsBeforeWriting(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(src, "a.txt"), rnd(2048, 1))

	out := runExpectFail(t, "sync", src, dst, testLBArg, testSBArg,
		"--expect-src", dst, "--expect-dst", src)
	if !strings.Contains(out, "方向与配置方向不一致") {
		t.Fatalf("错误信息不含方向说明:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(dst, "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("被拒绝的运行不应写入任何数据文件")
	}
	if strings.Contains(out, "同步任务开始") {
		t.Fatalf("被拒绝的运行不应进入同步阶段：%s", out)
	}
}

// 方向一致时正常执行，只读占用不影响读取输入侧。
func TestExpectDirectionMatchRuns(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(src, "a.txt"), rnd(2048, 2))

	run(t, "sync", src, dst, testLBArg, testSBArg, "--yes",
		"--expect-src", src, "--expect-dst", dst)
	assertTreesEqual(t, src, dst)
}

// 参数里的目录必须已存在：写错的路径不能被加锁顺带创建出来。
// 否则源目录打错时会扫到空目录，按镜像语义把目标清空。
func TestSyncRejectsMissingDirWithoutCreating(t *testing.T) {
	root := t.TempDir()
	gone := filepath.Join(root, "typo")
	writeFile(t, filepath.Join(root, "dst", "keep.txt"), []byte("keep"))

	out := runExpectFail(t, "sync", gone, filepath.Join(root, "dst"), "--yes")
	if !strings.Contains(out, "目录不存在") {
		t.Fatalf("应提示目录不存在:\n%s", out)
	}
	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Fatalf("被拒绝的路径不应被创建: %s", gone)
	}
	if b, err := os.ReadFile(filepath.Join(root, "dst", "keep.txt")); err != nil || string(b) != "keep" {
		t.Fatalf("目标目录不应被改动: %v %q", err, b)
	}
}

// 合并模式（GUI 子进程）下，标准输出与标准错误写入同一日志时行序必须与终端一致。
func TestLogMergedKeepsOrder(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	_, a, b := setup(t)
	writeFile(t, filepath.Join(a, "a.txt"), []byte("alpha"))
	// 源侧带 .blocksync，触发「按排除规则跳过」这条 stdout 输出
	writeFile(t, filepath.Join(a, ".blocksync", "marker"), []byte("x"))
	if err := os.MkdirAll(b, 0o755); err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(t.TempDir(), "merged.log")
	out := run(t, "sync", a, b, "--yes", testLBArg, testSBArg,
		"--log-file", logPath, "--log-merged")
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(data)
	// 逐文件行必须完整：不得被 stdout 的跳过提示劈开
	if strings.Contains(logText, "a.txt按排除规则") {
		t.Fatalf("逐文件行被 stdout 输出插入:\n%s", logText)
	}
	// 跳过提示应在逐文件行之后出现（与终端顺序一致）
	skipIdx := strings.Index(logText, "按排除规则跳过")
	lastRowIdx := strings.LastIndex(logText, "] 完成  a.txt")
	if skipIdx < 0 || lastRowIdx < 0 || skipIdx < lastRowIdx {
		t.Fatalf("日志行序与终端不一致:\n%s\n--- 终端 ---\n%s", logText, out)
	}
}

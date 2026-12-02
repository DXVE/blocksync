//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"blocksync/internal/state"
)

// newTestLogEdit 创建与日志区同样式的只读多行编辑框，并装入空模型；用例锁在该 OS 线程上。
// 窗口绑定创建它的线程，跨线程发消息会阻塞，因此整个用例不换线程。
func newTestLogEdit(t *testing.T) (syscall.Handle, func()) {
	t.Helper()
	runtime.LockOSThread()
	hInst, _, _ := kernel32.NewProc("GetModuleHandleW").Call(0)
	h, _, _ := pCreateWindowExW.Call(0, uintptr(unsafe.Pointer(u16("EDIT"))), 0,
		wsPopup|wsVisible|esMultiline|esAutovscroll|esReadonly, 0, 0, 400, 300, 0, 0, hInst, 0)
	if h == 0 {
		runtime.UnlockOSThread()
		t.Skip("无法创建编辑框，跳过界面用例")
	}
	oldLog, oldRun, oldView, oldSink := hLog, runLog, logView, logSink
	hLog, runLog, logSink = syscall.Handle(h), nil, nil
	logView = &logModel{limit: 500000}
	return hLog, func() {
		pDestroyWindow.Call(h)
		hLog, runLog, logView, logSink = oldLog, oldRun, oldView, oldSink
		runtime.UnlockOSThread()
	}
}

// 回归用例：用户点过日志、插入点停在中间后，新行仍必须落在末尾。
func TestAppendLogTextAppendsAtEnd(t *testing.T) {
	logEdit, cleanup := newTestLogEdit(t)
	defer cleanup()

	appendLogText([]string{"第一行", "第二行"})
	pSendMessageW.Call(uintptr(logEdit), emSetSel, 2, 2) // 模拟点击后插入点落在第一行内

	appendLogText([]string{"错误: 写入失败"})

	got := getText(logEdit)
	if !strings.HasSuffix(strings.TrimSpace(got), "错误: 写入失败") {
		t.Fatalf("新行应追加到末尾，实际日志为:\n%s", got)
	}
	if !strings.HasPrefix(got, "第一行\r\n第二行\r\n") {
		t.Fatalf("原有内容应保持不变，实际日志为:\n%s", got)
	}
}

// 回归用例：超过上限时从头部整行丢弃最旧内容，控件与模型保持一致。
func TestAppendLogTextDropsOldestLines(t *testing.T) {
	logEdit, cleanup := newTestLogEdit(t)
	defer cleanup()

	logView.limit = 20
	for _, l := range []string{"旧一", "旧二", "旧三", "旧四", "旧五", "新六"} {
		appendLogText([]string{l})
	}

	got := getText(logEdit)
	if strings.Contains(got, "旧一") {
		t.Fatalf("超限后最旧的行应被丢弃，实际日志为:\n%s", got)
	}
	if !strings.HasSuffix(strings.TrimSpace(got), "新六") {
		t.Fatalf("最新行应在末尾，实际日志为:\n%s", got)
	}
	if uintptr(logView.chars) != logLen() {
		t.Fatalf("模型字符数 %d 与控件字符数 %d 不一致", logView.chars, logLen())
	}
}

// 模型单独校验：连续写入始终不超上限，且保留最新行。
func TestLogModelTrimKeepsNewest(t *testing.T) {
	m := &logModel{limit: 30}
	for i := 1; i <= 10; i++ {
		m.add([]string{fmt.Sprintf("第%d行", i)})
		if m.chars > m.limit {
			t.Fatalf("字符数 %d 超过上限 %d", m.chars, m.limit)
		}
	}
	if want := "第10行\r\n"; !strings.HasSuffix(m.text(), want) {
		t.Fatalf("最新行应保留，实际模型尾部为:\n%s", m.text())
	}
}

// 读端不得像 Scanner 那样在超长行或读错误处静默结束。
func TestReadLogStreamKeepsLongLines(t *testing.T) {
	long := strings.Repeat("x", 2<<20)
	var got []string
	err := readLogStream(strings.NewReader("a\r\n"+long+"\n末尾无换行"), func(l string) {
		got = append(got, l)
	})
	if err != nil {
		t.Fatalf("正常读到 EOF 不应报错: %v", err)
	}
	if len(got) != 3 || got[0] != "a" || got[1] != long || got[2] != "末尾无换行" {
		t.Fatalf("应交付 3 行（含超长行与末尾不完整行），实际 %d 行", len(got))
	}
}

func TestReadLogStreamReportsError(t *testing.T) {
	boom := errors.New("管道坏了")
	if err := readLogStream(errReader{err: boom}, func(string) {}); !errors.Is(err, boom) {
		t.Fatalf("读取错误应原样返回，得到 %v", err)
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// 日志文件：写入内容可读回，超过保留期的旧文件在启动时清理。
func TestLogFileSinkWritesAndPrunes(t *testing.T) {
	base := t.TempDir()
	t.Setenv("LOCALAPPDATA", base)

	logDir := filepath.Join(base, "blocksync", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(logDir, "gui-20200101-000000-1.log")
	if err := os.WriteFile(stale, []byte("旧内容"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}

	s := openLogFile(time.Now())
	if s == nil {
		t.Fatal("应能建立日志文件")
	}
	s.write("错误: 写入失败", "完成：扫描 287 个")
	s.close()

	data, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatalf("读取日志文件失败: %v", err)
	}
	if got := string(data); !strings.Contains(got, "错误: 写入失败") || !strings.Contains(got, "完成：扫描 287 个") {
		t.Fatalf("日志文件内容不完整:\n%s", got)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("超过保留期的旧日志应在启动时被清理")
	}
}

// appendLog 必须同时写入界面队列与日志文件。
func TestAppendLogWritesFile(t *testing.T) {
	base := t.TempDir()
	t.Setenv("LOCALAPPDATA", base)

	oldSink, oldQueue := logSink, logQueue
	logSink = openLogFile(time.Now())
	if logSink == nil {
		t.Fatal("应能建立日志文件")
	}
	path := logSink.path
	defer func() {
		logSink.close()
		logSink, logQueue = oldSink, oldQueue
	}()

	appendLog("错误: 写入失败")
	logSink.close()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取日志文件失败: %v", err)
	}
	if !strings.Contains(string(data), "错误: 写入失败") {
		t.Fatalf("日志文件应包含追加的内容，实际为:\n%s", data)
	}
}

func TestMassDeleteHint(t *testing.T) {
	logText := "输入：A\n输出：B\n错误: 本次将删除 120 个文件（输入目录共 500 个），超过安全上限 100。请先确认方向与两个目录无误，再加 --allow-mass-delete 重新执行"
	got := massDeleteHint(logText)
	if got == "" {
		t.Fatal("应识别出超量删除提示")
	}
	if massDeleteHint("错误: 目录不存在: X") != "" {
		t.Fatal("普通错误不应触发超量删除提示")
	}
}

// 确认框正文只保留方向提醒与总量统计；汇总行缺失时省略统计行，不阻断确认流程。
func TestConfirmDlgBody(t *testing.T) {
	lines := []string{
		"输入：A",
		"准备从 A 同步到 B",
		"  截短 1 个文件：目标端更大，写入后末尾 1.7 GiB 会被丢弃",
		"预计新增 3 个文件，改动 6 个文件，删除 2 个文件",
	}
	got := confirmDlgBody(`D:\工作资料\项目文件`, `E:\备份\项目文件`, lines)
	want := "准备从 D:\\工作资料\\项目文件\n同步到 E:\\备份\\项目文件\n\n" +
		"当前同步为镜像模式，请确认方向正确\n预计新增 3 个文件，改动 6 个文件，删除 2 个文件\n\n确认继续吗？"
	if got != want {
		t.Fatalf("确认框正文不符：\n%s", got)
	}
	got = confirmDlgBody("A", "B", []string{"无关行"})
	want = "准备从 A\n同步到 B\n\n当前同步为镜像模式，请确认方向正确\n\n确认继续吗？"
	if got != want {
		t.Fatalf("汇总行缺失时的正文不符：\n%s", got)
	}
}

// 超量删除弹窗从 CLI 错误行提取数量与上限，命令行开关建议不进弹窗。
func TestMassDeleteNumbersPattern(t *testing.T) {
	hint := "错误: 本次将删除 156 个文件（输入目录共 3 个），超过安全上限 100。请先确认方向与两个目录无误，再加 --allow-mass-delete 重新执行"
	m := massDeleteNumbersPattern.FindStringSubmatch(hint)
	if m == nil || m[1] != "156" || m[2] != "100" {
		t.Fatalf("应提取到数量与上限，实际 %v", m)
	}
}

func TestValidateExcludeTextLineNumber(t *testing.T) {
	err := validateExcludeText("cache\n\n[abc\n")
	if err == nil {
		t.Fatal("非法通配符未被发现")
	}
	if !strings.Contains(err.Error(), "第 3 行") {
		t.Fatalf("行号应按原始行计算，得到: %v", err)
	}
	if err := validateExcludeText("cache\n\n\n*.tmp\n"); err != nil {
		t.Fatalf("合法规则被误报: %v", err)
	}
}

// 「完成」行与进度行同号，不能推进进度条。
func TestProgressOfIgnoresDoneLines(t *testing.T) {
	if _, _, ok := progressOf("[2/7] 完成  a.vmdk"); ok {
		t.Fatal("完成行不应推进进度")
	}
	if c, n, ok := progressOf("[2/7] 哈希计算  a.vmdk  1 MiB"); !ok || c != 2 || n != 7 {
		t.Fatalf("哈希计算行应推进进度: c=%d n=%d ok=%v", c, n, ok)
	}
	if c, n, ok := progressOf("[2/7] 更新  a.vmdk  （源文件修改时间变化）  变化 1 MiB / 共 2 MiB"); !ok || c != 2 || n != 7 {
		t.Fatalf("进度行解析错误: c=%d n=%d ok=%v", c, n, ok)
	}
	if _, _, ok := progressOf("完成：扫描 7 个，改动 4 个"); ok {
		t.Fatal("汇总行不应推进进度")
	}
}

// 折叠只影响界面：appendLogFile 写文件但不入界面队列。
func TestAppendLogFileSkipsQueue(t *testing.T) {
	base := t.TempDir()
	t.Setenv("LOCALAPPDATA", base)

	oldSink, oldQueue := logSink, logQueue
	logQueue = nil
	logSink = openLogFile(time.Now())
	if logSink == nil {
		t.Fatal("应能建立日志文件")
	}
	path := logSink.path
	defer func() {
		logSink.close()
		logSink, logQueue = oldSink, oldQueue
	}()

	appendLogFile("未变行只进文件")
	if len(logQueue) != 0 {
		t.Fatalf("只写文件的接口不应进入界面队列: %v", logQueue)
	}
	logSink.close()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取日志文件失败: %v", err)
	}
	if !strings.Contains(string(data), "未变行只进文件") {
		t.Fatalf("日志文件应包含该行，实际为:\n%s", data)
	}
}

// 逐文件行要能解出表格字段：状态、路径、变化量与完成标记。
func TestParseTableRow(t *testing.T) {
	cases := []struct {
		line   string
		status string
		path   string
		amount string
		done   bool
	}{
		{"[2/7] 哈希计算  24H2-Windows11-cl1/x-s001.vmdk  1.2 GiB",
			"哈希计算", "24H2-Windows11-cl1/x-s001.vmdk", "1.2 GiB", false},
		{"[2/7] 更新  24H2-Windows11-cl1/x-s001.vmdk  （源文件修改时间变化）  变化 327.3 MiB / 共 1.2 GiB",
			"更新", "24H2-Windows11-cl1/x-s001.vmdk", "变化 327.3 MiB / 共 1.2 GiB", false},
		{"[4/7] 新增  sub/new.vmdk  23.1 MiB", "新增", "sub/new.vmdk", "23.1 MiB", false},
		{"[5/7] 无变化  vmware.log  （源索引不存在）", "无变化", "vmware.log", "—", false},
		{"[6/7] 更新  big.bin  截断到 12.0 MiB", "更新", "big.bin", "截断到 12.0 MiB", false},
		{"[7/7] 删除  old.bin  （源端已不存在）", "删除", "old.bin", "—", false},
		{"[7/7] 完成  old.bin", "完成", "old.bin", "", true},
	}
	for _, c := range cases {
		row, ok := parseTableRow(c.line)
		if !ok {
			t.Fatalf("应解析为逐文件行: %s", c.line)
		}
		if row.status != c.status || row.path != c.path || row.amount != c.amount || row.done != c.done {
			t.Fatalf("解析结果不符: %+v", row)
		}
	}
	if _, ok := parseTableRow("完成：扫描 7 个，改动 4 个"); ok {
		t.Fatal("汇总行不是逐文件行")
	}
}

func TestFormatTableRow(t *testing.T) {
	row := tableRow{idx: "[2/7]", status: "更新", path: "a.vmdk", amount: "变化 1.0 MiB / 共 2.0 MiB"}
	if got, want := formatTableRow(row, "a.vmdk", true), "[2/7]\t更新\ta.vmdk\t变化 1.0 MiB / 共 2.0 MiB\t完成"; got != want {
		t.Fatalf("行格式错误: %q", got)
	}
	if got := formatTableRow(row, "a.vmdk", false); strings.HasSuffix(got, "完成") {
		t.Fatalf("未完成行不应带完成列: %q", got)
	}
}

// 超宽时中间省略：保留头部与尾部，总宽不超限。
func TestFitPathMiddleEllipsis(t *testing.T) {
	widthOf := func(s string) int { return len([]rune(s)) * 10 }
	name := "24H2-Windows11-cl1-split-000001-s001.vmdk"
	got := fitPath(name, 200, widthOf)
	if !strings.Contains(got, "…") {
		t.Fatalf("超宽时应省略: %q", got)
	}
	if widthOf(got) > 200 {
		t.Fatalf("省略后仍超宽: %q", got)
	}
	if !strings.HasSuffix(got, "s001.vmdk") || !strings.HasPrefix(got, "24H2") {
		t.Fatalf("应保留首尾: %q", got)
	}
	if fitPath("a.vmdk", 200, widthOf) != "a.vmdk" {
		t.Fatal("放得下时不应改动")
	}
}

// 制表位换算：写入带 tab 的行后，各字段起点应落在设计列位上。
func TestLogTabColumnsAlign(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hInst, _, _ := kernel32.NewProc("GetModuleHandleW").Call(0)
	face := u16("Segoe UI")
	fh := int(-12)
	font, _, _ := pCreateFontW.Call(uintptr(fh), 0, 0, 0, 400, 0, 0, 0, 1, 0, 0, 5, 0, uintptr(unsafe.Pointer(face)))

	oldFont, oldDC, oldLog, oldView := uiFont, hMeasureDC, hLog, logView
	uiFont = syscall.Handle(font)
	hMeasureDC, _, _ = pCreateCompatDC.Call(0)
	pSelectObject.Call(hMeasureDC, uintptr(uiFont))

	h, _, _ := pCreateWindowExW.Call(0, uintptr(unsafe.Pointer(u16("EDIT"))), 0,
		wsPopup|wsVisible|esMultiline|esAutovscroll|esAutohscroll|esReadonly, 0, 0, 1100, 292, 0, 0, hInst, 0)
	if h == 0 {
		t.Skip("无法创建编辑框")
	}
	hLog, logView = syscall.Handle(h), &logModel{limit: 500000}
	defer func() {
		pDestroyWindow.Call(h)
		pDeleteDC.Call(hMeasureDC)
		pDeleteObject.Call(uintptr(uiFont))
		uiFont, hMeasureDC, hLog, logView = oldFont, oldDC, oldLog, oldView
	}()

	setupLogColumns()
	const line = "[1/7]\t无变化\taaaaaaaaaa\t变化 1.0 MiB / 共 2.0 GiB\t完成"
	setText(hLog, line)

	// EM_POSFROMCHAR 取每个字段首字符的 x 坐标（低 16 位）
	xAt := func(idx int) int {
		r, _, _ := pSendMessageW.Call(uintptr(hLog), emPosFromChar, uintptr(idx), 0)
		return int(r & 0xFFFF)
	}
	var rc rect
	pGetClientRect.Call(uintptr(hLog), uintptr(unsafe.Pointer(&rc)))
	w := int(rc.right - rc.left)
	want := []int{int(float64(w) * 0.08), int(float64(w) * 0.22), int(float64(w) * 0.69)}
	// 字段首字符在行内的索引：无=4, a=src 起点, 变=数量起点, 完=完成起点
	pos := []int{len([]rune("[1/7]\t")), len([]rune("[1/7]\t无变化\t")), len([]rune("[1/7]\t无变化\taaaaaaaaaa\t")), len([]rune("[1/7]\t无变化\taaaaaaaaaa\t变化 1.0 MiB / 共 2.0 GiB\t"))}
	for i, p := range pos[:3] {
		got := xAt(p)
		if got < want[i]-3 || got > want[i]+3 {
			t.Fatalf("第 %d 列起点 %d，期望 %d（控件宽 %d）", i+2, got, want[i], w)
		}
	}
	wantDone := int(float64(w) * 0.93)
	if got := xAt(pos[3]); got < wantDone-3 || got > wantDone+3 {
		t.Fatalf("完成列起点 %d，期望 %d", got, wantDone)
	}
}

// 哈希计算行与同号结果行就地替换，完成行再补完成列；普通行之后不再覆盖。
func TestLogTableAppendsThenCompletes(t *testing.T) {
	var got []string
	sink := rowSink{
		append:  func(s string) { got = append(got, "A "+s) },
		replace: func(s string) { got = append(got, "R "+s) },
	}
	var table logTable

	calc, _ := parseTableRow("[1/2] 哈希计算  a.vmdk  2.0 MiB")
	table.start(calc, sink)
	if len(got) != 1 || got[0] != "A [1/2]	哈希计算	a.vmdk	2.0 MiB" {
		t.Fatalf("哈希计算行应立即显示，实际 %q", got)
	}

	r1, _ := parseTableRow("[1/2] 更新  a.vmdk  （源文件长度变化）  变化 1.0 MiB / 共 2.0 MiB")
	table.start(r1, sink)
	if want := "R [1/2]	更新	a.vmdk	变化 1.0 MiB / 共 2.0 MiB"; len(got) != 2 || got[1] != want {
		t.Fatalf("同序号结果行应覆盖哈希计算行，期望 %q，实际 %q", want, got)
	}

	table.finish("[1/2]", "[1/2] 完成  a.vmdk", sink)
	if want := "R [1/2]	更新	a.vmdk	变化 1.0 MiB / 共 2.0 MiB	完成"; len(got) != 3 || got[2] != want {
		t.Fatalf("完成行应覆盖同一行并补完成列，期望 %q，实际 %q", want, got)
	}

	// 已完结的行不再被覆盖：后面的行一律追加
	r2, _ := parseTableRow("[2/2] 无变化  b.log")
	table.start(r2, sink)
	if len(got) != 4 || !strings.HasPrefix(got[3], "A [2/2]	无变化	b.log") {
		t.Fatalf("新行应追加，实际 %q", got)
	}

	// 被普通行打断（close）后，即使序号相同也不再覆盖
	table.close()
	table.start(r2, sink)
	if len(got) != 5 || !strings.HasPrefix(got[4], "A ") {
		t.Fatalf("普通行之后应重新追加，实际 %q", got)
	}

	table.finish("[9/9]", "[9/9] 完成  x", sink)
	if len(got) != 6 || got[5] != "A [9/9] 完成  x" {
		t.Fatalf("孤立完成行应原样追加，实际 %q", got)
	}
}

// 原地刷新只改动最后一行：前置行保留，模型字符数与控件一致。
func TestReplaceLastLogLineOverwritesTail(t *testing.T) {
	logEdit, cleanup := newTestLogEdit(t)
	defer cleanup()

	appendLogText([]string{"表头", "[1/2]\t更新\ta.vmdk\t变化 1.0 MiB / 共 2.0 MiB"})
	replaceLastLogLine("[1/2]\t更新\ta.vmdk\t变化 1.5 MiB / 共 4.0 MiB")
	replaceLastLogLine("[1/2]\t更新\ta.vmdk\t变化 1.0 MiB / 共 2.0 MiB\t完成")

	got := getText(logEdit)
	want := "表头\r\n[1/2]\t更新\ta.vmdk\t变化 1.0 MiB / 共 2.0 MiB\t完成\r\n"
	if got != want {
		t.Fatalf("末尾行应被覆盖，实际:\n%q", got)
	}
	if uintptr(logView.chars) != logLen() {
		t.Fatalf("模型字符数 %d 与控件字符数 %d 不一致", logView.chars, logLen())
	}
}

// 端到端：结果行到达即显示，完成行到达后同一文件在日志区仍只占一行。
func TestLogQueueShowsRowThenCompletes(t *testing.T) {
	_, cleanup := newTestLogEdit(t)
	defer cleanup()

	mu.Lock()
	logQueue = nil
	mu.Unlock()
	appendLogText([]string{"同步任务开始…"})

	var table logTable
	sink := rowSink{append: logDisplayLine, replace: logDisplayReplace}
	step := func(line string) {
		row, ok := parseTableRow(line)
		if !ok {
			t.Fatalf("应解析为逐文件行: %s", line)
		}
		if row.done {
			table.finish(row.idx, line, sink)
		} else {
			table.start(row, sink)
		}
		flushPendingLog()
	}

	step("[1/2] 哈希计算  a.vmdk  240.0 MiB")
	if want := "同步任务开始…\r\n[1/2]\t哈希计算\ta.vmdk\t240.0 MiB\r\n"; getText(hLog) != want {
		t.Fatalf("哈希计算行应立即显示，实际:\n%q", getText(hLog))
	}

	step("[1/2] 更新  a.vmdk  （源文件修改时间变化）  变化 6.0 MiB / 共 240.0 MiB")
	if want := "同步任务开始…\r\n[1/2]\t更新\ta.vmdk\t变化 6.0 MiB / 共 240.0 MiB\r\n"; getText(hLog) != want {
		t.Fatalf("结果行应覆盖哈希计算行，实际:\n%q", getText(hLog))
	}

	step("[1/2] 完成  a.vmdk")
	want := "同步任务开始…\r\n[1/2]\t更新\ta.vmdk\t变化 6.0 MiB / 共 240.0 MiB\t完成\r\n"
	if got := getText(hLog); got != want {
		t.Fatalf("完成列应补在同一行上，实际:\n%q", got)
	}
	if uintptr(logView.chars) != logLen() {
		t.Fatalf("模型字符数 %d 与控件字符数 %d 不一致", logView.chars, logLen())
	}
}

// 反向应用判定：同一对目录首尾对调才算反向；不同目录对或任一侧为空都不算。
func TestReversedFromMain(t *testing.T) {
	cases := []struct {
		name     string
		mainS    string
		mainD    string
		formS    string
		formD    string
		reversed bool
	}{
		{"首尾对调", `S:\codemove`, `C:\data`, `C:\data`, `S:\codemove`, true},
		{"大小写与尾斜杠", `s:\codemove`, `C:\data`, `C:\data\`, `S:\codemove`, true},
		{"方向一致", `S:\codemove`, `C:\data`, `S:\codemove`, `C:\data`, false},
		{"不同目录对", `S:\a`, `C:\a`, `S:\b`, `C:\b`, false},
		{"表单为空", ``, ``, `C:\data`, `S:\codemove`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			defer setTestDirs(c.mainS, c.mainD)()
			if got := reversedFromMain(c.formS, c.formD); got != c.reversed {
				t.Fatalf("reversedFromMain(%q,%q) = %v，期望 %v", c.formS, c.formD, got, c.reversed)
			}
		})
	}
}

// setTestDirs 用内存编辑框模拟主界面两个目录框；返回恢复函数。
func setTestDirs(src, dst string) func() {
	oldSrc, oldDst := hEditSrc, hEditDst
	hEditSrc, hEditDst = newTestEdit(src), newTestEdit(dst)
	return func() {
		pDestroyWindow.Call(uintptr(hEditSrc))
		pDestroyWindow.Call(uintptr(hEditDst))
		hEditSrc, hEditDst = oldSrc, oldDst
	}
}

// newTestEdit 创建一个单行编辑框并写入文本。
func newTestEdit(text string) syscall.Handle {
	hInst, _, _ := kernel32.NewProc("GetModuleHandleW").Call(0)
	h, _, _ := pCreateWindowExW.Call(0, uintptr(unsafe.Pointer(u16("EDIT"))), uintptr(unsafe.Pointer(u16(text))),
		wsPopup|esAutohscroll, 0, 0, 300, 24, 0, 0, hInst, 0)
	return syscall.Handle(h)
}

// 上次运行方向存在且两侧目录都在时必须原样恢复，即使它不属于任何配置、
// 且与生效配置方向相反——否则重启会把用户手动交换的方向静默改回。
// 方向是唯一状态：启动时按 SrcDir→DstDir 原样回填，不存在第二条来源。
func TestStartupDirsUsesConfigDirection(t *testing.T) {
	root := t.TempDir()
	a := filepath.Join(root, "a")
	b := filepath.Join(root, "b")
	for _, d := range []string{a, b} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &state.Config{SrcDir: b, DstDir: a}
	if gotS, gotD := startupDirs(cfg); gotS != b || gotD != a {
		t.Fatalf("应按配置方向 %s→%s 回填，实际 %s→%s", b, a, gotS, gotD)
	}
}

// 方向里的目录不存在时不回填，避免把失效路径塞进输入框。
func TestStartupDirsEmptyWhenDirGone(t *testing.T) {
	root := t.TempDir()
	a := filepath.Join(root, "a")
	b := filepath.Join(root, "b")
	if err := os.MkdirAll(a, 0o755); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(root, "gone")
	cfg := &state.Config{SrcDir: gone, DstDir: b}
	if gotS, gotD := startupDirs(cfg); gotS != "" || gotD != "" {
		t.Fatalf("目录不存在时不应回填，实际 %s→%s", gotS, gotD)
	}
}

// 记录方向写的是生效方向本身，因为方向只有这一份状态。
func TestRememberDirsWritesConfigDirection(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	cfg := &state.Config{SrcDir: `C:\a`, DstDir: `E:\a`}
	if err := state.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	rememberDirs(`E:\a`, `C:\a`)
	got, err := state.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got.SrcDir != `E:\a` || got.DstDir != `C:\a` {
		t.Fatalf("应把方向写到生效字段，实际 src=%q dst=%q", got.SrcDir, got.DstDir)
	}
}

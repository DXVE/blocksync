//go:build windows

// BlockSync-GUI：只收集路径与选项，调用内置的 BlockSync-CLI 执行，并把输出回显到窗口。
package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"blocksync/internal/mirror"
	"blocksync/internal/scan"
	"blocksync/internal/state"
	"blocksync/internal/version"
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	user32   = syscall.NewLazyDLL("user32.dll")
	gdi32    = syscall.NewLazyDLL("gdi32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	ole32    = syscall.NewLazyDLL("ole32.dll")
	comctl32 = syscall.NewLazyDLL("comctl32.dll")

	pRegisterClassExW        = user32.NewProc("RegisterClassExW")
	pCreateWindowExW         = user32.NewProc("CreateWindowExW")
	pDefWindowProcW          = user32.NewProc("DefWindowProcW")
	pDestroyWindow           = user32.NewProc("DestroyWindow")
	pShowWindow              = user32.NewProc("ShowWindow")
	pUpdateWindow            = user32.NewProc("UpdateWindow")
	pGetMessageW             = user32.NewProc("GetMessageW")
	pTranslateMessage        = user32.NewProc("TranslateMessage")
	pDispatchMessageW        = user32.NewProc("DispatchMessageW")
	pPostQuitMessage         = user32.NewProc("PostQuitMessage")
	pSendMessageW            = user32.NewProc("SendMessageW")
	pSetWindowTextW          = user32.NewProc("SetWindowTextW")
	pGetWindowTextW          = user32.NewProc("GetWindowTextW")
	pGetWindowTextLengthW    = user32.NewProc("GetWindowTextLengthW")
	pSetTimer                = user32.NewProc("SetTimer")
	pKillTimer               = user32.NewProc("KillTimer")
	pMessageBoxW             = user32.NewProc("MessageBoxW")
	pEnableWindow            = user32.NewProc("EnableWindow")
	pSetProcessDPIAware      = user32.NewProc("SetProcessDPIAware")
	pSetDPIAwarenessCtx      = user32.NewProc("SetProcessDpiAwarenessContext")
	pGetDpiForSystem         = user32.NewProc("GetDpiForSystem")
	pAdjustWindowRectEx      = user32.NewProc("AdjustWindowRectEx")
	pCreateMenu              = user32.NewProc("CreateMenu")
	pCreatePopupMenu         = user32.NewProc("CreatePopupMenu")
	pAppendMenuW             = user32.NewProc("AppendMenuW")
	pDeleteMenu              = user32.NewProc("DeleteMenu")
	pGetMenuItemCount        = user32.NewProc("GetMenuItemCount")
	pDrawMenuBar             = user32.NewProc("DrawMenuBar")
	pLoadCursorW             = user32.NewProc("LoadCursorW")
	pGetSystemMetrics        = user32.NewProc("GetSystemMetrics")
	pSetWindowPos            = user32.NewProc("SetWindowPos")
	pGetWindowRect           = user32.NewProc("GetWindowRect")
	pGetClientRect           = user32.NewProc("GetClientRect")
	pPostMessageW            = user32.NewProc("PostMessageW")
	pDialogBoxIndirectParamW = user32.NewProc("DialogBoxIndirectParamW")
	pEndDialog               = user32.NewProc("EndDialog")
	pGetDlgItem              = user32.NewProc("GetDlgItem")
	pSetFocus                = user32.NewProc("SetFocus")
	pGetForegroundWindow     = user32.NewProc("GetForegroundWindow")
	pSetForegroundWindow     = user32.NewProc("SetForegroundWindow")
	pBringWindowToTop        = user32.NewProc("BringWindowToTop")

	pCreateFontW    = gdi32.NewProc("CreateFontW")
	pDeleteObject   = gdi32.NewProc("DeleteObject")
	pCreateCompatDC = gdi32.NewProc("CreateCompatibleDC")
	pDeleteDC       = gdi32.NewProc("DeleteDC")
	pSelectObject   = gdi32.NewProc("SelectObject")
	pGetTextExtent  = gdi32.NewProc("GetTextExtentPoint32W")

	pSHBrowseForFolderW   = shell32.NewProc("SHBrowseForFolderW")
	pSHGetPathFromIDListW = shell32.NewProc("SHGetPathFromIDListW")
	pShellExecuteW        = shell32.NewProc("ShellExecuteW")
	pCoTaskMemFree        = ole32.NewProc("CoTaskMemFree")

	pInitCommonControlsEx = comctl32.NewProc("InitCommonControlsEx")
)

const (
	wsChild   = 0x40000000
	wsVisible = 0x10000000
	wsTabStop = 0x00010000
	wsBorder  = 0x00800000
	wsVScroll = 0x00200000

	esMultiline   = 0x0004
	esAutovscroll = 0x0040
	esAutohscroll = 0x0080
	esReadonly    = 0x0800

	bsPushbutton    = 0x00000000
	bsAutoCheckbox  = 0x00000003
	bsDefPushbutton = 0x00000001
	bmGetCheck      = 0x00F0
	bmSetCheck      = 0x00F1

	esWantReturn = 0x1000

	ssSunken      = 0x00000500
	ssCenterImage = 0x00000200
	ssRight       = 0x00000002

	wsPopup   = 0x80000000
	wsCaption = 0x00C00000
	wsSysMenu = 0x00080000

	pbsSmooth  = 0x0001
	pbsMarquee = 0x0008

	wmCreate     = 0x0001
	wmInitDialog = 0x0110
	wmDestroy    = 0x0002
	wmClose      = 0x0010
	wmSetFont    = 0x0030
	wmCommand    = 0x0111
	wmTimer      = 0x0113

	emSetSel      = 0x00B1
	emReplaceSel  = 0x00C2
	emSetLimitTxt = 0x00C5
	emScrollCaret = 0x00B7
	emSetTabStops = 0x00CB
	emPosFromChar = 0x00D6

	pbmSetPos     = 0x0402
	pbmSetRange32 = 0x0406
	pbmSetMarquee = 0x040A

	mbOk          = 0x00000000
	mbYesNo       = 0x00000004
	mbIconError   = 0x00000010
	mbIconWarning = 0x00000030
	mbIconInfo    = 0x00000040
	idYes         = 6
	mbDefButton2  = 0x00000100

	// idProfileBase 是「配置」菜单里每条配置的命令号起点，其余编号顺延。
	idProfileBase = 4000

	mfString     = 0x00000000
	mfPopup      = 0x00000010
	mfSeparator  = 0x00000800
	mfByPosition = 0x00000400
	mfGrayed     = 0x00000001

	swShow = 5

	swpNoSize   = 0x0001
	swpNoZOrder = 0x0004

	dsSetFont    = 0x0040
	dsModalFrame = 0x0080
	atomButton   = 0x0080
	atomEdit     = 0x0081
	atomStatic   = 0x0082

	wmNotify            = 0x004E
	wmBringFront        = 0x0400 + 1 // WM_APP+1：由后台线程投递，请求把主窗口拉回前台
	iccListView         = 0x00000001 // ICC_LISTVIEW_CLASSES
	lvnSelChange        = 0xFFFFFF9B // LVN_SELCHANGE（-101）
	lvsReport           = 0x0001
	lvsSingleSel        = 0x0004
	lvsShowSelAlways    = 0x0008
	lvsExFullRowSelect  = 0x00000020
	lvisSelected        = 0x0002
	lvisFocused         = 0x0001
	lvniSelected        = 0x0002
	lvmFirst            = 0x1000
	lvmDeleteAllItems   = lvmFirst + 9
	lvmGetNextItem      = lvmFirst + 12
	lvmEnsureVisible    = lvmFirst + 19
	lvmSetItemState     = lvmFirst + 43
	lvmInsertItemW      = lvmFirst + 77
	lvmSetItemTextW     = lvmFirst + 116
	lvmInsertColumnW    = lvmFirst + 97
	lvmSetExtendedStyle = lvmFirst + 54
	lvifText            = 0x0001
	lvcfText            = 0x0004
	lvcfWidth           = 0x0002
	lvcfSubItem         = 0x0008
	lvcfmtLeft          = 0x0000
)

type wndClassEx struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     syscall.Handle
	hIcon         syscall.Handle
	hCursor       syscall.Handle
	hbrBackground syscall.Handle
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       syscall.Handle
}

type msgT struct {
	hwnd    syscall.Handle
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      struct{ x, y int32 }
}

type rect struct{ left, top, right, bottom int32 }

type sizeT struct{ cx, cy int32 }

type browseInfo struct {
	hwndOwner      syscall.Handle
	pidlRoot       uintptr
	pszDisplayName *uint16
	lpszTitle      *uint16
	ulFlags        uint32
	lpfn           uintptr
	lParam         uintptr
	iImage         int32
}

type initCommonControlsEx struct {
	dwSize uint32
	dwICC  uint32
}

type nmhdr struct {
	hwndFrom syscall.Handle
	idFrom   uintptr
	code     uint32
}

// lvColumn 对应 LVCOLUMNW；字段顺序与 C 结构一致。
type lvColumn struct {
	mask       uint32
	fmt        int32
	cx         int32
	pszText    *uint16
	cchTextMax int32
	iSubItem   int32
	iImage     int32
	iOrder     int32
}

// lvItem 对应 LVITEMW；字段顺序与 C 结构一致。
type lvItem struct {
	mask       uint32
	iItem      int32
	iSubItem   int32
	state      uint32
	stateMask  uint32
	pszText    *uint16
	cchTextMax int32
	iImage     int32
	lParam     uintptr
	iIndent    int32
	iGroupID   int32
	cColumns   uint32
	puColumns  uintptr
	piColFmt   *int32
	iGroup     int32
}

// appliedProfile 记录弹窗里“应用并关闭”选中的配置，供回到主界面后回填。
type appliedProfile struct {
	name, src, dst string
	ok             bool
}

const (
	idEditSrc  = 1001
	idEditDst  = 1002
	idBSrc     = 1003
	idBDst     = 1004
	idChkVer   = 1005
	idChkFull  = 1006
	idSync     = 1007
	idDry      = 1008
	idCancel   = 1009
	idOpen     = 1011
	idStatus   = 1012
	idProg     = 1013
	idLog      = 1014
	idOpenSrc  = 1016
	idCfgMgr   = 1018
	idOpenLogs = 1019
	timerID    = 1

	idCfgList      = 3001
	idCfgName      = 3002
	idCfgSrc       = 3003
	idCfgDst       = 3004
	idCfgEx        = 3005
	idCfgBrowseSrc = 3006
	idCfgBrowseDst = 3007
	idCfgSample    = 3008
	idCfgNew       = 3010
	idCfgSave      = 3011
	idCfgDelete    = 3012
	idCfgApply     = 3013

	idDlgCancel = 2
)

// 逐文件阶段：计算哈希与处理（写入、校验）。状态栏按它切换文案。
const (
	phaseCalc = "calc"
	phaseProc = "proc"
)

var (
	hInstance syscall.Handle
	mainHwnd  syscall.Handle
	uiFont    syscall.Handle
	scale     = 1.0

	hEditSrc, hEditDst            syscall.Handle
	hBtnBrowseSrc, hBtnBrowseDst  syscall.Handle
	hChkVerify, hChkFull          syscall.Handle
	hBtnSync, hBtnDry, hBtnCancel syscall.Handle
	hBtnCfgMgr                    syscall.Handle
	hStatus, hProgress, hLog      syscall.Handle
	hMenuCfg                      syscall.Handle
	// curProfile 是本次运行选中的配置名；启动时为空，不跨启动记忆。
	curProfile  string
	hMeasureDC  uintptr // 日志区字体度量用，读取协程独占
	logColWidth int     // 文件列可用像素宽度

	mu         sync.Mutex
	logQueue   []logEvent
	progCur    int
	progTotal  int
	progKnown  bool
	finished   bool
	exitCode   int
	procExited bool
	readerDone bool
	running    bool
	cancelled  bool
	runPhase   string // 当前逐文件阶段：phaseCalc / phaseProc
	runStart   time.Time
	proc       *exec.Cmd
	runLog     []string // 本次运行的全部输出行（仅界面线程读写），结束判定不能只看最后一批

	logSink      *logFileSink // 本次启动的日志文件；打开失败为 nil
	logPathShown bool         // 日志文件路径是否已在界面上提示过

	lastSrc, lastDst                                   string
	lastDry, lastVerify, lastFull, lastForce, lastMass bool

	hCfgDlg, hCfgList                  syscall.Handle
	hCfgName, hCfgSrc, hCfgDst, hCfgEx syscall.Handle
	hCfgBrowseSrc, hCfgBrowseDst       syscall.Handle
	cfgDlgCfg                          *state.Config
	cfgDlgSel                          string
	cfgDraftSrc, cfgDraftDst           string
	cfgDlgDirty                        bool
	cfgListBusy                        bool
	cfgApplied                         appliedProfile
)

// excludeSample 排除列表的基础示例，首次打开对话框时预填。
var excludeSample = []string{
	`\System Volume Information\`,
	`\$Recycle.Bin\`,
	`\RECYCLE?\`,
	`\Recovery\`,
	`\Config.Msi\`,
	`\pagefile.sys`,
	`\hiberfil.sys`,
	`\swapfile.sys`,
	`desktop.ini`,
	`thumbs.db`,
	`.DS_Store`,
}

// seedExcludes 为尚无排除记录的目录对写入示例规则作为默认值；
// 已有记录（包括用户清空后留下的空列表）保持不动，不会被重新填充。
func seedExcludes(cfg *state.Config) bool {
	changed := false
	for _, p := range cfg.Profiles {
		if p.SrcDir == "" || p.DstDir == "" {
			continue
		}
		if cfg.ExcludesFor(p.SrcDir, p.DstDir) != nil {
			continue
		}
		cfg.SetExcludes(p.SrcDir, p.DstDir, append([]string(nil), excludeSample...))
		changed = true
	}
	return changed
}

func sz(v int) int { return int(float64(v)*scale + 0.5) }

func u16(s string) *uint16 {
	p, err := syscall.UTF16PtrFromString(s)
	if err != nil {
		p, _ = syscall.UTF16PtrFromString("")
	}
	return p
}

func getText(h syscall.Handle) string {
	n, _, _ := pGetWindowTextLengthW.Call(uintptr(h))
	if n == 0 {
		return ""
	}
	buf := make([]uint16, n+2)
	pGetWindowTextW.Call(uintptr(h), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return syscall.UTF16ToString(buf)
}

func setText(h syscall.Handle, s string) {
	pSetWindowTextW.Call(uintptr(h), uintptr(unsafe.Pointer(u16(s))))
}

func createChild(parent syscall.Handle, class, text string, style uint32, x, y, w, h int, id int) syscall.Handle {
	r, _, _ := pCreateWindowExW.Call(0,
		uintptr(unsafe.Pointer(u16(class))),
		uintptr(unsafe.Pointer(u16(text))),
		uintptr(style),
		uintptr(sz(x)), uintptr(sz(y)), uintptr(sz(w)), uintptr(sz(h)),
		uintptr(parent), uintptr(id), uintptr(hInstance), 0)
	hh := syscall.Handle(r)
	if uiFont != 0 && hh != 0 {
		pSendMessageW.Call(uintptr(hh), wmSetFont, uintptr(uiFont), 1)
	}
	return hh
}

func create(class, text string, style uint32, x, y, w, h int, id int) syscall.Handle {
	return createChild(mainHwnd, class, text, style, x, y, w, h, id)
}

func enable(h syscall.Handle, on bool) {
	v := uintptr(0)
	if on {
		v = 1
	}
	pEnableWindow.Call(uintptr(h), v)
}

func msgBoxOwner(owner syscall.Handle, text string, flags uint32) int {
	r, _, _ := pMessageBoxW.Call(uintptr(owner),
		uintptr(unsafe.Pointer(u16(text))),
		uintptr(unsafe.Pointer(u16("blocksync"))), uintptr(flags))
	return int(r)
}

func msgBox(text string, flags uint32) int {
	return msgBoxOwner(mainHwnd, text, flags)
}

// ---------- 配置（与命令行共用） ----------

// currentDirs 返回界面上的输入、输出目录。
func currentDirs() (string, string) {
	return strings.TrimSpace(getText(hEditSrc)), strings.TrimSpace(getText(hEditDst))
}

// reversedFromMain 判断给定方向是否与主界面当前方向相反（同一对目录、首尾对调）。
// 任一侧为空或不是同一对目录时返回 false。
func reversedFromMain(src, dst string) bool {
	curSrc, curDst := currentDirs()
	if curSrc == "" || curDst == "" || src == "" || dst == "" {
		return false
	}
	return state.SameDir(curSrc, dst) && state.SameDir(curDst, src)
}

// ensureExe 把内置主程序释放到临时目录，返回路径与清理函数。
// 只使用内置副本，避免与外部 exe 版本不一致。
func ensureExe() (string, func(), error) {
	if len(embeddedCLI) == 0 {
		return "", nil, errors.New("当前界面程序未内置主程序，请用 build.cmd 重新构建")
	}
	f, err := os.CreateTemp("", "blocksync-*.exe")
	if err != nil {
		return "", nil, fmt.Errorf("创建临时文件失败: %w", err)
	}
	p := f.Name()
	cleanup := func() { _ = os.Remove(p) }
	if _, err := f.Write(embeddedCLI); err != nil {
		f.Close()
		cleanup()
		return "", nil, fmt.Errorf("释放主程序失败: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", nil, err
	}
	return p, cleanup, nil
}

// massDeleteHint 返回失败日志中的超量删除提示行；没有则返回空串。
func massDeleteHint(logText string) string {
	for _, line := range strings.Split(logText, "\n") {
		if strings.Contains(line, "超过安全上限") {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// ---------- 目录选择 ----------

// browseFolder 以主窗口为 owner 选择目录。
func browseFolder(title string) string {
	return browseFolderFor(mainHwnd, title)
}

// browseFolderFor 以指定窗口为 owner 选择目录；从模态对话框内调用时传对话框句柄，
// 避免主窗口在浏览框关闭后被错误地启用或激活。
func browseFolderFor(owner syscall.Handle, title string) string {
	buf := make([]uint16, syscall.MAX_PATH)
	bi := browseInfo{
		hwndOwner:      owner,
		pszDisplayName: &buf[0],
		lpszTitle:      u16(title),
		ulFlags:        0x0001 | 0x0040, // BIF_RETURNONLYFSDIRS | BIF_NEWDIALOGSTYLE
	}
	pidl, _, _ := pSHBrowseForFolderW.Call(uintptr(unsafe.Pointer(&bi)))
	if pidl == 0 {
		return ""
	}
	defer pCoTaskMemFree.Call(pidl)
	out := make([]uint16, syscall.MAX_PATH)
	ok, _, _ := pSHGetPathFromIDListW.Call(pidl, uintptr(unsafe.Pointer(&out[0])))
	if ok == 0 {
		return ""
	}
	return syscall.UTF16ToString(out)
}

// bringToFront 把窗口拉回前台；已在前台时不重复激活，避免打断用户。
func bringToFront(h syscall.Handle) {
	if h == 0 {
		return
	}
	if r, _, _ := pGetForegroundWindow.Call(); syscall.Handle(r) == h {
		return
	}
	pSetForegroundWindow.Call(uintptr(h))
	pBringWindowToTop.Call(uintptr(h))
}

var iccOnce sync.Once

// initCommonControls 加载 comctl32 的列表视图类；重复调用无副作用。
func initCommonControls() {
	iccOnce.Do(func() {
		icc := initCommonControlsEx{dwSize: uint32(unsafe.Sizeof(initCommonControlsEx{})), dwICC: iccListView}
		pInitCommonControlsEx.Call(uintptr(unsafe.Pointer(&icc)))
	})
}

// ---------- 日志区 ----------

// logModel 是日志区的显示模型：保存当前显示的整行，控件只是它的视图。
// 超过上限时按整行丢弃最旧的内容，完整日志由日志文件保留。
type logModel struct {
	lines []string
	chars int // UTF-16 字符数（含行尾换行），与 EDIT 控件的字符计数一致
	limit int
}

// logView 是界面日志的显示模型，跨运行保留。
var logView = &logModel{limit: 500000}

// utf16Len 返回字符串的 UTF-16 字符数，与 EDIT 控件的字符计数单位一致。
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// lineChars 返回一条日志行在控件里占用的字符数（含行尾换行）。
func lineChars(s string) int { return utf16Len(s) + 2 }

// linesChars 返回一组日志行的字符数合计。
func linesChars(lines []string) int {
	n := 0
	for _, l := range lines {
		n += lineChars(l)
	}
	return n
}

// add 把新行并入模型，返回需要从控件头部删除的字符数与真正要追加的行。
// 丢弃按整行进行，并一次腾到上限的八成，避免每批都从头部删一次。
func (m *logModel) add(lines []string) (drop uintptr, keep []string) {
	add := linesChars(lines)
	if m.chars+add <= m.limit {
		m.lines = append(m.lines, lines...)
		m.chars += add
		return 0, lines
	}
	target := m.limit * 7 / 8
	n := 0
	for n < len(m.lines) && (m.chars+add > m.limit || m.chars > target) {
		c := lineChars(m.lines[n])
		m.chars -= c
		drop += uintptr(c)
		n++
	}
	keep = lines
	for len(keep) > 1 && m.chars+linesChars(keep) > m.limit {
		keep = keep[1:]
	}
	m.lines = append(m.lines[:0], m.lines[n:]...)
	m.lines = append(m.lines, keep...)
	m.chars += linesChars(keep)
	return drop, keep
}

// text 返回模型对应的完整日志文本，用于重建控件。
func (m *logModel) text() string {
	if len(m.lines) == 0 {
		return ""
	}
	return strings.Join(m.lines, "\r\n") + "\r\n"
}

// logEvent 一条待写入日志区的动作：追加新行，或覆盖最后一行（补完成列）。
type logEvent struct {
	text    string
	replace bool
}

func appendLog(lines ...string) {
	mu.Lock()
	logSink.write(lines...)
	for _, l := range lines {
		logQueue = append(logQueue, logEvent{text: l})
	}
	mu.Unlock()
}

// appendLogFile 只写入日志文件、不在界面显示，用于运行边界标记。
func appendLogFile(lines ...string) {
	mu.Lock()
	logSink.write(lines...)
	mu.Unlock()
}

// logLen 返回日志区当前的字符数，等于可用的插入位置。
func logLen() uintptr {
	n, _, _ := pGetWindowTextLengthW.Call(uintptr(hLog))
	return n
}

// rebuildLog 按模型重写整个日志区；模型与控件失步时用它自愈。
func rebuildLog() {
	setText(hLog, logView.text())
	end := logLen()
	pSendMessageW.Call(uintptr(hLog), emSetSel, end, end)
	pSendMessageW.Call(uintptr(hLog), emScrollCaret, 0, 0)
}

// appendLogEvents 按顺序写入一批日志动作：replace 覆盖界面最后一行，用于补完成列。
func appendLogEvents(events []logEvent) {
	var batch []string
	for _, ev := range events {
		if !ev.replace {
			batch = append(batch, ev.text)
			continue
		}
		appendLogText(batch)
		batch = nil
		replaceLastLogLine(ev.text)
	}
	appendLogText(batch)
}

// replaceLastLogLine 用新文本覆盖日志区最后一行，模型与控件同步更新。
// 最后一行一定在控件末尾，起点按该行字符数（含行尾换行）从尾部倒推，
// 与 rebuildLog 使用同一个字符计数单位。仅在界面线程调用。
func replaceLastLogLine(line string) {
	if len(logView.lines) == 0 {
		appendLogText([]string{line})
		return
	}
	old := logView.lines[len(logView.lines)-1]
	logView.lines[len(logView.lines)-1] = line
	logView.chars += lineChars(line) - lineChars(old)
	if n := len(runLog); n > 0 {
		runLog[n-1] = line
	}
	end, want := logLen(), uintptr(lineChars(old))
	if end < want {
		// 控件内容比模型短，说明与模型失步，按模型整体重建
		rebuildLog()
		return
	}
	start := end - want
	pSendMessageW.Call(uintptr(hLog), emSetSel, start, start+uintptr(utf16Len(old)))
	pSendMessageW.Call(uintptr(hLog), emReplaceSel, 0, uintptr(unsafe.Pointer(u16(line))))
	pSendMessageW.Call(uintptr(hLog), emScrollCaret, 0, 0)

	if uintptr(logView.chars) != logLen() {
		rebuildLog()
	}
}

// appendLogText 把一组行追加到日志区末尾；仅在界面线程调用。
// 插入点按文本长度显式定位：只读控件里 EM_SETSEL(-1,-1) 只收起选区、不移动插入点，
// 用户点过或选过日志后插入点停在中间，后续行会插进旧内容中间，最新日志看似卡住。
// 超过上限时从头部整行丢弃，控件与模型保持同步；完整内容以日志文件为准。
func appendLogText(lines []string) {
	if len(lines) == 0 {
		return
	}
	drop, keep := logView.add(lines)
	runLog = append(runLog, lines...)
	if len(runLog) > 2000 {
		runLog = append(runLog[:0], runLog[len(runLog)-2000:]...)
	}
	if drop > logLen() {
		// 控件内容与模型对不上（外部截断、控件长度上限），按模型整体重建
		rebuildLog()
		return
	}
	if drop > 0 {
		pSendMessageW.Call(uintptr(hLog), emSetSel, 0, drop)
		pSendMessageW.Call(uintptr(hLog), emReplaceSel, 0, uintptr(unsafe.Pointer(u16(""))))
	}
	text := strings.Join(keep, "\r\n") + "\r\n"
	end := logLen()
	pSendMessageW.Call(uintptr(hLog), emSetSel, end, end)
	pSendMessageW.Call(uintptr(hLog), emReplaceSel, 0, uintptr(unsafe.Pointer(u16(text))))
	pSendMessageW.Call(uintptr(hLog), emScrollCaret, 0, 0)

	if uintptr(logView.chars) != logLen() {
		rebuildLog()
	}
}

// ---------- 日志区表格 ----------

// 日志区按 5 列排版：序号 / 状态 / 文件 / 变化量 / 完成。
// 列由控件制表位对齐；窗口固定尺寸，列宽在启动时算一次。
type tableRow struct {
	idx    string // [i/N]
	status string
	path   string // 相对路径，未截断
	amount string // 变化量；无变化与删除填 —
	done   bool   // 是否已收到该文件的完成行
}

// changeReasons 是 CLI 逐文件行里路径后的原因括注，解析时整段剥掉。
var changeReasons = map[string]bool{
	"全量比对": true, "源索引不存在": true, "源文件长度变化": true,
	"源文件修改时间变化": true, "块大小不同": true, "源索引不可用": true,
	"源端已不存在": true,
}

// parseTableRow 从 CLI 的逐文件行里解出表格字段；不是逐文件行时返回 false。
func parseTableRow(line string) (tableRow, bool) {
	m := mirror.ProgressPattern.FindStringSubmatch(line)
	if m == nil || !strings.HasPrefix(line, "[") {
		return tableRow{}, false
	}
	status, tail, _ := strings.Cut(m[3], "  ")
	row := tableRow{idx: "[" + m[1] + "/" + m[2] + "]", status: strings.TrimSpace(status)}
	if row.status == mirror.DoneMarker {
		row.done = true
		row.path = strings.TrimSpace(tail)
		return row, true
	}
	row.path, row.amount = splitDetail(tail)
	return row, true
}

// splitDetail 从「路径 +（原因）+ 说明」里拆出路径与变化量。
// 字段之间固定两个半角空格；原因是已知取值的全角括号段，解析时剥掉。
func splitDetail(tail string) (path, amount string) {
	fields := strings.Split(tail, "  ")
	path = fields[0]
	fields = fields[1:]
	if len(fields) > 0 && strings.HasPrefix(fields[0], "（") && strings.HasSuffix(fields[0], "）") {
		if changeReasons[fields[0][len("（"):len(fields[0])-len("）")]] {
			fields = fields[1:]
		}
	}
	amount = strings.Join(fields, "  ")
	if amount == "" {
		amount = "—"
	}
	return strings.TrimRight(path, " "), amount
}

// formatTableRow 把一条记录渲染成表格行；done 时在行尾补完成列。
func formatTableRow(r tableRow, pathText string, done bool) string {
	var b strings.Builder
	b.WriteString(r.idx)
	b.WriteString("\t")
	b.WriteString(r.status)
	b.WriteString("\t")
	b.WriteString(pathText)
	b.WriteString("\t")
	b.WriteString(r.amount)
	if done {
		b.WriteString("\t")
		b.WriteString(mirror.DoneMarker)
	}
	return b.String()
}

// fitPath 把路径压进给定像素宽度，超出时中间省略、保留首尾。
// 尾部比例更大，保住 split-000001-s001.vmdk 这类靠后缀区分的名字。
func fitPath(s string, maxPx int, widthOf func(string) int) string {
	if maxPx <= 0 || widthOf(s) <= maxPx {
		return s
	}
	r := []rune(s)
	if len(r) <= 1 {
		return s
	}
	best := ""
	lo, hi := 1, len(r)-1
	for lo <= hi {
		keep := (lo + hi) / 2
		head := keep * 2 / 5
		if head < 1 {
			head = 1
		}
		tail := keep - head
		cand := string(r[:head]) + "…" + string(r[len(r)-tail:])
		if widthOf(cand) <= maxPx {
			best = cand
			lo = keep + 1
		} else {
			hi = keep - 1
		}
	}
	if best == "" {
		return "…"
	}
	return best
}

// textWidth 用日志区字体量一段文字的像素宽度；hMeasureDC 由读取协程独占。
func textWidth(s string) int {
	if hMeasureDC == 0 || s == "" {
		return 0
	}
	p, err := syscall.UTF16FromString(s)
	if err != nil {
		return 0
	}
	var sz sizeT
	pGetTextExtent.Call(hMeasureDC, uintptr(unsafe.Pointer(&p[0])), uintptr(len(p)-1), uintptr(unsafe.Pointer(&sz)))
	return int(sz.cx)
}

// tabUnitPixels 实测 1 个制表位单位对应的像素宽度：
// 先写两行探针量出制表位落点，再按比例换算，避免依赖字体度量的隐含规则。
func tabUnitPixels() float64 {
	probe := func(units uint32) int {
		pSendMessageW.Call(uintptr(hLog), emSetTabStops, 1, uintptr(unsafe.Pointer(&units)))
		setText(hLog, "a	b")
		r, _, _ := pSendMessageW.Call(uintptr(hLog), emPosFromChar, 2, 0)
		return int(r & 0xFFFF)
	}
	x1, x2 := probe(100), probe(300)
	setText(hLog, "")
	pSendMessageW.Call(uintptr(hLog), emSetTabStops, 0, 0) // 恢复默认制表位
	if x2 <= x1 {
		return 0
	}
	return float64(x2-x1) / 200
}

// setupLogColumns 按控件实际宽度设置制表位，并记下文件名列的像素宽度。
func setupLogColumns() {
	var rc rect
	pGetClientRect.Call(uintptr(hLog), uintptr(unsafe.Pointer(&rc)))
	w := int(rc.right - rc.left)
	if w <= 0 {
		return
	}
	factor := tabUnitPixels()
	if factor <= 0 {
		factor = 1.8
	}
	edges := []float64{0.08, 0.22, 0.69, 0.93}
	var stops [4]uint32
	for i, e := range edges {
		px := float64(w) * e
		stops[i] = uint32(px/factor + 0.5)
	}
	pSendMessageW.Call(uintptr(hLog), emSetTabStops, uintptr(len(stops)), uintptr(unsafe.Pointer(&stops[0])))
	logColWidth = int(float64(w)*edges[2]) - int(float64(w)*edges[1]) - 12
}

// logDisplayLine 只把一行放进界面队列，不写日志文件。
func logDisplayLine(line string) {
	mu.Lock()
	logQueue = append(logQueue, logEvent{text: line})
	mu.Unlock()
}

// logDisplayReplace 把一行放进界面队列，覆盖界面最后一行。
func logDisplayReplace(line string) {
	mu.Lock()
	logQueue = append(logQueue, logEvent{text: line, replace: true})
	mu.Unlock()
}

// rowSink 接收折叠后的表格行：append 追加新行，replace 覆盖界面最后一行补完成列。
type rowSink struct {
	append  func(string)
	replace func(string)
}

// logTable 把 CLI 的逐文件行折叠成界面里的一行：结果行到达就立即显示，
// 同序号的完成行随后覆盖这一行补上完成列，因此同一文件只占一行。
type logTable struct {
	cur *tableRow // 当前可补完成列的行；nil 表示最后一行已完结或不是逐文件行
}

// start 处理一条未完成的逐文件行：立即追加显示，并记为可补完成列的行。
// 同一序号的行（哈希计算 → 结果）就地替换，一个文件始终只占一行。
func (t *logTable) start(row tableRow, sink rowSink) {
	cp := row
	if t.cur != nil && t.cur.idx == row.idx {
		sink.replace(formatTableRow(row, fitPath(row.path, logColWidth, textWidth), false))
		t.cur = &cp
		return
	}
	t.cur = &cp
	sink.append(formatTableRow(row, fitPath(row.path, logColWidth, textWidth), false))
}

// finish 处理完成行：序号一致时覆盖成带完成列的行，否则原样追加。
func (t *logTable) finish(idx, raw string, sink rowSink) {
	if t.cur == nil || t.cur.idx != idx {
		sink.append(raw)
		return
	}
	row := *t.cur
	t.cur = nil
	sink.replace(formatTableRow(row, fitPath(row.path, logColWidth, textWidth), true))
}

// close 结束当前行：其后到达的不再是逐文件行，不能再覆盖它。
func (t *logTable) close() { t.cur = nil }

// progressOf 从逐文件行里取进度；完成行与进度行同号，不算进度。
func progressOf(line string) (cur, total int, ok bool) {
	m := mirror.ProgressPattern.FindStringSubmatch(line)
	if m == nil {
		return 0, 0, false
	}
	if strings.HasPrefix(strings.TrimSpace(m[3]), mirror.DoneMarker) {
		return 0, 0, false
	}
	cur, _ = strconv.Atoi(m[1])
	total, _ = strconv.Atoi(m[2])
	return cur, total, total > 0
}

// readLogStream 逐行读取子进程输出并交给 onLine，直到读到 EOF；返回非 EOF 的读取错误。
// 行长度不设上限：超长行会累积后整行交付，不会像 Scanner 那样连后续输出一起丢掉。
func readLogStream(r io.Reader, onLine func(string)) error {
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadString('\n')
		line = strings.TrimSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\r")
		if line != "" || err == nil {
			onLine(line)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// runVerb 返回日志文件里用于标记运行类型的词。
func runVerb(dry bool) string {
	if dry {
		return "dry-run"
	}
	return "sync"
}

// runOptions 把本次运行的非默认选项拼成日志标记，默认配置不写。
func runOptions(verify, full, force, allowMass bool) string {
	var opts []string
	if verify {
		opts = append(opts, "--verify")
	}
	if full {
		opts = append(opts, "--full")
	}
	if force {
		opts = append(opts, "--force")
	}
	if allowMass {
		opts = append(opts, "--allow-mass-delete")
	}
	if len(opts) == 0 {
		return ""
	}
	return " [" + strings.Join(opts, " ") + "]"
}

// flushPendingLog 立即写入队列中已有的行；仅在界面线程调用。
func flushPendingLog() {
	mu.Lock()
	events := logQueue
	logQueue = nil
	mu.Unlock()
	appendLogEvents(events)
}

// lockExists 只检查目录锁是否存在，不读取内容。
func lockExists(dir string) bool {
	_, err := os.Stat(filepath.Join(state.Dir(dir), "lock"))
	return err == nil
}

// ---------- 执行 ----------

func startRun(dry, verify, full, force, allowMass bool) {
	src := strings.TrimSpace(getText(hEditSrc))
	dst := strings.TrimSpace(getText(hEditDst))
	if src == "" || dst == "" {
		msgBox("请先从「配置」菜单选择一条配置。", mbOk|mbIconError)
		return
	}
	if strings.EqualFold(filepath.Clean(src), filepath.Clean(dst)) {
		msgBox("输入目录和输出目录不能是同一个。", mbOk|mbIconError)
		return
	}
	// 方向必须来自已保存的配置：手输、粘贴、浏览选目录都只是草稿，不是人的确认
	if curProfile == "" {
		msgBox("本次方向没有对应的配置。\n\n请先从「配置」菜单选择一条配置；若要使用当前目录，请到「配置管理」里保存成配置。",
			mbOk|mbIconError)
		return
	}
	cfg, err := state.LoadConfig()
	if err != nil || cfg == nil {
		msgBox("读取配置失败，已停止。", mbOk|mbIconError)
		return
	}
	expectSrc, expectDst, reason := directionCheck(cfg, curProfile, src, dst)
	if reason != "" {
		if expectSrc == "" && expectDst == "" {
			curProfile = ""
		}
		msgBox(reason, mbOk|mbIconError)
		return
	}
	// 每次运行都过一道方向确认：卡片正文只引用即将执行的参数
	if msgBox(directionCard(curProfile, src, dst), mbYesNo|mbIconWarning) != idYes {
		return
	}
	exe, cleanup, err := ensureExe()
	if err != nil {
		msgBox(err.Error(), mbOk|mbIconError)
		return
	}

	args := []string{"sync", src, dst,
		"--expect-src", expectSrc, "--expect-dst", expectDst}
	if dry {
		args = append(args, "--dry-run")
	}
	if verify {
		args = append(args, "--verify")
	}
	if full {
		args = append(args, "--full")
	}
	if force {
		args = append(args, "--force")
	}
	if allowMass {
		args = append(args, "--allow-mass-delete")
	}
	lastSrc, lastDst = src, dst
	lastDry, lastVerify, lastFull, lastForce, lastMass = dry, verify, full, force, allowMass

	mu.Lock()
	progCur, progTotal, progKnown = 0, 0, false
	finished, exitCode = false, 0
	procExited, readerDone = false, false
	cancelled = false
	runPhase = ""
	runStart = time.Now()
	mu.Unlock()
	// 先把上一次运行遗留的行写入，再插入分隔行，保证先后顺序
	flushPendingLog()
	runLog = nil
	if !logPathShown {
		logPathShown = true
		if logSink != nil {
			appendLog("日志文件：" + logSink.path)
		} else {
			appendLog("提示：日志文件不可用，本次只在界面保留日志")
		}
	}
	// 日志文件里记下本次运行的边界，事后可按运行定位
	appendLogFile(fmt.Sprintf("===== %s  %s  配置=%s  %s -> %s%s =====", time.Now().Format("2006-01-02 15:04:05"), runVerb(dry), curProfile, src, dst, runOptions(verify, full, force, allowMass)))
	appendLog("配置：" + curProfile + "　" + src + " → " + dst)
	if logLen() > 0 {
		appendLog("")
	}
	// 每次运行都以分隔行开头，长日志里便于区分各轮操作
	if dry {
		appendLog("----- 测试比对 -----")
	} else {
		appendLog("----- 同步 -----")
	}
	if dry {
		for _, d := range []string{src, dst} {
			if lockExists(d) {
				appendLog(fmt.Sprintf("提示：检测到目录锁 %s，测试比对只读执行，不受影响", filepath.Join(state.Dir(d), "lock")))
			}
		}
	}
	if dry {
		setText(hStatus, "正在比对…")
	} else {
		setText(hStatus, "正在同步…")
	}

	r, w, err := os.Pipe()
	if err != nil {
		cleanup()
		msgBox(err.Error(), mbOk|mbIconError)
		return
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		cleanup()
		w.Close()
		r.Close()
		msgBox(err.Error(), mbOk|mbIconError)
		return
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdin = inR
	cmd.Stdout = w
	cmd.Stderr = w
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	if err := cmd.Start(); err != nil {
		inR.Close()
		inW.Close()
		w.Close()
		r.Close()
		cleanup()
		msgBox("启动失败："+err.Error(), mbOk|mbIconError)
		return
	}
	w.Close()
	inR.Close()
	proc = cmd
	running = true
	setRunningUI(true)

	go func() {
		defer r.Close()
		var recent []string
		var table logTable
		sink := rowSink{append: logDisplayLine, replace: logDisplayReplace}
		onLine := func(line string) {
			if row, ok := parseTableRow(line); ok {
				// 日志文件保留 CLI 原始行，界面才做表格化
				appendLogFile(line)
				mu.Lock()
				if row.status == mirror.CalcMarker {
					runPhase = phaseCalc
				} else {
					runPhase = phaseProc
				}
				mu.Unlock()
				if row.done {
					table.finish(row.idx, line, sink)
				} else {
					table.start(row, sink)
					if c, t, ok := progressOf(line); ok {
						mu.Lock()
						progCur, progTotal, progKnown = c, t, true
						mu.Unlock()
					}
				}
			} else {
				table.close()
				appendLog(line)
			}
			if strings.Contains(line, "已取消") {
				mu.Lock()
				cancelled = true
				mu.Unlock()
			}
			if strings.Contains(line, mirror.ConfirmMarker) {
				// 子进程打印该行后停在标准输入等待答复
				// 弹窗只保留方向提醒与总量统计，逐文件明细留在日志区
				body := confirmDlgBody(src, dst, recent)
				answer := "n\n"
				// 与命令行确认口径一致：默认否，回车不会误放行危险写入
				if msgBox(body, mbYesNo|mbIconWarning|mbDefButton2) == idYes {
					answer = "y\n"
				}
				_, _ = inW.Write([]byte(answer))
				// 确认框在读取协程里弹出，关闭后由界面线程把主窗口拉回前台
				pPostMessageW.Call(uintptr(mainHwnd), wmBringFront, 0, 0)
				return
			}
			recent = append(recent, line)
			if len(recent) > 12 {
				recent = recent[len(recent)-12:]
			}
		}
		err := readLogStream(r, onLine)
		// 进程被中止或中途失败时，最后一行已随到达即显示（完成列留空）
		table.close()
		if err != nil {
			// 不再静默结束：读取中断必须留下痕迹，否则错误行会凭空消失
			appendLog(fmt.Sprintf("提示：读取主程序输出中断（%v），其后的输出可能缺失", err))
		}
		// 读端排空且进程已退出，才允许界面开始下一次运行
		mu.Lock()
		readerDone = true
		if procExited {
			finished = true
		}
		mu.Unlock()
	}()

	go func() {
		err := cmd.Wait()
		inW.Close()
		cleanup() // 子进程已退出，删除临时释放的主程序
		code := 0
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
			} else {
				code = -1
			}
		}
		mu.Lock()
		exitCode, procExited = code, true
		if readerDone {
			finished = true
		}
		mu.Unlock()
	}()
}

// planTotalsPattern 匹配 CLI 确认摘要里的总量汇总行，供确认框提取新增/改动/删除计数。
var planTotalsPattern = regexp.MustCompile(`预计新增 (\d+) 个文件，改动 (\d+) 个文件，删除 (\d+) 个文件`)

// massDeleteNumbersPattern 从 CLI 超量删除错误行提取删除数量与安全上限。
var massDeleteNumbersPattern = regexp.MustCompile(`本次将删除 (\d+) 个文件.*?超过安全上限 (\d+)`)

// confirmDlgBody 组装同步确认框正文：方向提醒 + 总量统计 + 确认句。
// 总量来自日志尾部的引擎汇总行；解析不到时省略统计行，明细仍在日志区。
func confirmDlgBody(src, dst string, lines []string) string {
	body := fmt.Sprintf("准备从 %s\n同步到 %s\n\n当前同步为镜像模式，请确认方向正确", src, dst)
	for _, l := range lines {
		if m := planTotalsPattern.FindStringSubmatch(l); m != nil {
			body += fmt.Sprintf("\n预计新增 %s 个文件，改动 %s 个文件，删除 %s 个文件", m[1], m[2], m[3])
			break
		}
	}
	return body + "\n\n确认继续吗？"
}

func setRunningUI(on bool) {
	enable(hBtnSync, !on)
	enable(hBtnDry, !on)
	enable(hBtnBrowseSrc, !on)
	enable(hBtnBrowseDst, !on)
	enable(hBtnCfgMgr, !on)
	enable(hBtnCancel, on)
	enable(hEditSrc, !on)
	enable(hEditDst, !on)
	enable(hChkVerify, !on)
	enable(hChkFull, !on)
}

// buildMenu 创建菜单栏：目录操作与配置选择收进菜单，比对与同步留在主界面。
func buildMenu() syscall.Handle {
	menu, _, _ := pCreateMenu.Call()

	cfgMenu, _, _ := pCreatePopupMenu.Call()
	hMenuCfg = syscall.Handle(cfgMenu)
	pAppendMenuW.Call(menu, mfPopup, cfgMenu, uintptr(unsafe.Pointer(u16("配置"))))

	dir, _, _ := pCreatePopupMenu.Call()
	pAppendMenuW.Call(dir, mfString, idOpenSrc, uintptr(unsafe.Pointer(u16("打开原目录"))))
	pAppendMenuW.Call(dir, mfString, idOpen, uintptr(unsafe.Pointer(u16("打开输出目录"))))
	pAppendMenuW.Call(dir, mfSeparator, 0, 0)
	pAppendMenuW.Call(dir, mfString, idOpenLogs, uintptr(unsafe.Pointer(u16("打开日志目录"))))
	pAppendMenuW.Call(menu, mfPopup, dir, uintptr(unsafe.Pointer(u16("目录"))))

	return syscall.Handle(menu)
}

// rebuildProfileMenu 按当前配置列表重填「配置」菜单：每条配置一项，末尾是管理入口。
// 菜单项的命令号按 idProfileBase + 下标生成，下标与 Profiles 顺序一致。
func rebuildProfileMenu(cfg *state.Config) {
	if hMenuCfg == 0 {
		return
	}
	for {
		n, _, _ := pGetMenuItemCount.Call(uintptr(hMenuCfg))
		if int32(n) <= 0 {
			break
		}
		pDeleteMenu.Call(uintptr(hMenuCfg), 0, mfByPosition)
	}
	items := 0
	if cfg != nil {
		for i, p := range cfg.Profiles {
			if p.SrcDir == "" || p.DstDir == "" {
				continue
			}
			pAppendMenuW.Call(uintptr(hMenuCfg), mfString, uintptr(idProfileBase+i),
				uintptr(unsafe.Pointer(u16(p.Name))))
			items++
		}
	}
	if items == 0 {
		pAppendMenuW.Call(uintptr(hMenuCfg), mfString|mfGrayed, 0,
			uintptr(unsafe.Pointer(u16("（尚无配置）"))))
	}
	pAppendMenuW.Call(uintptr(hMenuCfg), mfSeparator, 0, 0)
	pAppendMenuW.Call(uintptr(hMenuCfg), mfString, idCfgMgr, uintptr(unsafe.Pointer(u16("配置管理…"))))
	if mainHwnd != 0 {
		pDrawMenuBar.Call(uintptr(mainHwnd))
	}
}

// applyProfileByIndex 把「配置」菜单里第 i 条配置填入主界面。
func applyProfileByIndex(i int) {
	cfg, err := state.LoadConfig()
	if err != nil || cfg == nil || i < 0 || i >= len(cfg.Profiles) {
		msgBox("读取配置失败，请重试。", mbOk|mbIconError)
		return
	}
	applyProfile(cfg.Profiles[i])
}

// applyProfile 把配置的方向填入两个目录框，并把配置名记为本次运行的声明来源。
// 界面方向从这一刻起与配置逐字一致；手改目录框会破坏这个一致性，运行前会被拒绝。
func applyProfile(p state.Profile) {
	if p.SrcDir == "" || p.DstDir == "" {
		msgBox("配置「"+p.Name+"」缺少方向，请先在配置管理里补全。", mbOk|mbIconError)
		return
	}
	if !dirExists(p.SrcDir) || !dirExists(p.DstDir) {
		msgBox("配置「"+p.Name+"」的目录当前不可用：\n"+p.SrcDir+"\n"+p.DstDir, mbOk|mbIconError)
		return
	}
	setText(hEditSrc, p.SrcDir)
	setText(hEditDst, p.DstDir)
	curProfile = p.Name
	setText(hStatus, profileLine(p))
}

// profileLine 是状态栏与日志里表示“哪个配置、什么方向”的同一句话。
func profileLine(p state.Profile) string {
	return "配置：" + p.Name + "　" + p.SrcDir + " → " + p.DstDir
}

// directionCheck 核对本次方向是否来自已选配置，返回期望方向与拒绝理由（理由为空即通过）。
// 期望方向会传给引擎做二次比对，这一层只负责人与提示。
func directionCheck(cfg *state.Config, profile, src, dst string) (expectSrc, expectDst, reason string) {
	if profile == "" {
		return "", "", "本次方向没有对应的配置。\r\n\r\n请先从「配置」菜单选择一条配置；若要使用当前目录，请到「配置管理」里保存成配置。"
	}
	_, p := cfg.FindProfile(profile)
	if p == nil {
		return "", "", "配置「" + profile + "」已不存在，请重新选择。"
	}
	if !state.SameDirection(src, dst, p.SrcDir, p.DstDir) {
		return p.SrcDir, p.DstDir, "方向与配置不一致，已停止：\r\n\r\n配置：" + p.SrcDir + " → " + p.DstDir +
			"\r\n当前：" + src + " → " + dst + "\r\n\r\n请重新选择配置，或把当前方向保存为新配置。"
	}
	return p.SrcDir, p.DstDir, ""
}

// directionCard 是每次运行前的方向确认卡，正文只引用即将执行的参数。
func directionCard(profile, src, dst string) string {
	return fmt.Sprintf("配置：%s\n\n本次同步：\n  %s\n  （只读）\n  ↓\n  %s\n  （会被镜像覆盖与删除）\n\n确认开始同步吗？", profile, src, dst)
}

// openFolder 用资源管理器打开指定目录。
func openFolder(path string) {
	if path == "" {
		return
	}
	pShellExecuteW.Call(0, uintptr(unsafe.Pointer(u16("open"))),
		uintptr(unsafe.Pointer(u16(path))), 0, 0, swShow)
}

// openLogDir 打开本机日志目录；目录尚不存在时先创建。
func openLogDir() {
	dir, err := state.LogsDir()
	if err != nil {
		msgBox("无法确定日志目录："+err.Error(), mbOk|mbIconError)
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		msgBox("日志目录不可用："+err.Error(), mbOk|mbIconError)
		return
	}
	openFolder(dir)
}

// ---------- 排除规则文本 ----------

// splitExcludeLines 按行拆分并去掉空行。
func splitExcludeLines(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

// validateExcludeText 校验每行规则的写法，返回第一条错误；行号按编辑框原始行计，空行占位。
func validateExcludeText(text string) error {
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if err := scan.ValidatePattern(line); err != nil {
			return fmt.Errorf("第 %d 行“%s”不是有效规则：%v", i+1, line, err)
		}
	}
	return nil
}

// getDlgItem 取对话框内指定 id 的控件句柄。
func getDlgItem(hwnd syscall.Handle, id int) syscall.Handle {
	r, _, _ := pGetDlgItem.Call(uintptr(hwnd), uintptr(id))
	return syscall.Handle(r)
}

// centerOnOwner 把窗口移到主窗口中央。
func centerOnOwner(hwnd syscall.Handle) {
	var dr, mr rect
	pGetWindowRect.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&dr)))
	pGetWindowRect.Call(uintptr(mainHwnd), uintptr(unsafe.Pointer(&mr)))
	w, h := int(dr.right-dr.left), int(dr.bottom-dr.top)
	x := int(mr.left) + (int(mr.right-mr.left)-w)/2
	y := int(mr.top) + (int(mr.bottom-mr.top)-h)/2
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	pSetWindowPos.Call(uintptr(hwnd), 0, uintptr(x), uintptr(y), 0, 0, swpNoSize|swpNoZOrder)
}

// ---------- 配置管理对话框 ----------

// configInitialSel 计算弹窗初始选中项：目录对命中配置时选中它；主界面已有目录但不对应
// 任何配置时返回草稿目录，让目录在表单里可见；都没有时退回生效配置或第一条。
func configInitialSel(cfg *state.Config, src, dst string) (sel, draftSrc, draftDst string) {
	if src != "" && dst != "" {
		if name := cfg.MatchProfile(src, dst); name != "" {
			return name, "", ""
		}
		return "", src, dst
	}
	if i, _ := cfg.FindProfile(cfg.ActiveProfile); i >= 0 {
		return cfg.ActiveProfile, "", ""
	}
	if len(cfg.Profiles) > 0 {
		return cfg.Profiles[0].Name, "", ""
	}
	return "", "", ""
}

// openConfigDialog 管理具名配置；在“应用并关闭”选中的配置会填入主界面两个目录框。
func openConfigDialog() {
	if running {
		return
	}
	cfg, err := state.LoadConfig()
	if err != nil {
		msgBox("读取配置失败："+err.Error(), mbOk|mbIconError)
		return
	}
	if cfg == nil {
		cfg = &state.Config{}
	}
	changed := cfg.EnsureProfile()
	if seedExcludes(cfg) {
		changed = true
	}
	if changed {
		if err := state.SaveConfig(cfg); err != nil {
			msgBox("保存配置失败："+err.Error(), mbOk|mbIconError)
			return
		}
	}
	cfgDlgCfg = cfg
	src, dst := currentDirs()
	cfgDlgSel, cfgDraftSrc, cfgDraftDst = configInitialSel(cfg, src, dst)
	cfgDlgDirty = false
	cfgApplied = appliedProfile{}
	// 列表视图类必须在对话框创建前注册
	initCommonControls()
	shown := showConfigDialog()
	cfgDlgCfg = nil
	if shown && cfgApplied.ok {
		setText(hEditSrc, cfgApplied.src)
		setText(hEditDst, cfgApplied.dst)
		curProfile = cfgApplied.name
		setText(hStatus, profileLine(state.Profile{Name: cfgApplied.name, SrcDir: cfgApplied.src, DstDir: cfgApplied.dst}))
	}
	bringToFront(mainHwnd)
}

// showConfigDialog 用系统模态对话框管理配置；返回是否成功显示。
func showConfigDialog() bool {
	tpl := buildConfigTemplate()
	ret, _, _ := pDialogBoxIndirectParamW.Call(
		uintptr(hInstance),
		uintptr(unsafe.Pointer(&tpl[0])),
		uintptr(mainHwnd),
		cfgDlgCallback(),
		0)
	runtime.KeepAlive(tpl)
	if ret == ^uintptr(0) {
		msgBox("无法打开配置管理对话框。", mbOk|mbIconError)
		return false
	}
	return true
}

var (
	cfgDlgCbOnce sync.Once
	cfgDlgCb     uintptr
)

// cfgDlgCallback 复用同一个对话框过程回调，避免重复注册占用回调槽位。
func cfgDlgCallback() uintptr {
	cfgDlgCbOnce.Do(func() { cfgDlgCb = syscall.NewCallback(cfgDlgProc) })
	return cfgDlgCb
}

// cfgDlgProc 配置管理对话框的窗口过程；激活、焦点与 ESC 由系统模态循环处理。
func cfgDlgProc(hwnd syscall.Handle, m uint32, wParam, lParam uintptr) uintptr {
	switch m {
	case wmInitDialog:
		hCfgDlg = hwnd
		hCfgList = getDlgItem(hwnd, idCfgList)
		hCfgName = getDlgItem(hwnd, idCfgName)
		hCfgSrc = getDlgItem(hwnd, idCfgSrc)
		hCfgDst = getDlgItem(hwnd, idCfgDst)
		hCfgEx = getDlgItem(hwnd, idCfgEx)
		hCfgBrowseSrc = getDlgItem(hwnd, idCfgBrowseSrc)
		hCfgBrowseDst = getDlgItem(hwnd, idCfgBrowseDst)
		if hCfgList == 0 {
			msgBoxOwner(hwnd, "列表控件不可用，只能编辑当前配置。", mbOk|mbIconWarning)
		}
		pSendMessageW.Call(uintptr(hCfgName), emSetLimitTxt, 260, 0)
		pSendMessageW.Call(uintptr(hCfgSrc), emSetLimitTxt, 1000, 0)
		pSendMessageW.Call(uintptr(hCfgDst), emSetLimitTxt, 1000, 0)
		pSendMessageW.Call(uintptr(hCfgEx), emSetLimitTxt, 100000, 0)
		cfgListInit()
		cfgRefreshList(cfgDlgSel)
		cfgFillForm(cfgDlgSel)
		centerOnOwner(hwnd)
		if hCfgList != 0 {
			pSetFocus.Call(uintptr(hCfgList))
		}
		return 1

	case wmNotify:
		if lParam == 0 || hCfgList == 0 {
			return 0
		}
		// 对话框过程只能把 lParam 声明为整型槽位，通知结构由系统投递
		n := (*nmhdr)(unsafe.Pointer(lParam))
		if n.hwndFrom == hCfgList && n.code == lvnSelChange {
			cfgSelectCurrent()
		}
		return 0

	case wmCommand:
		// 只接管本对话框的按钮，编辑框的 EN_CHANGE 等通知交回对话框管理器
		switch int(wParam & 0xFFFF) {
		case idCfgNew:
			cfgNewDraft()
		case idCfgSave:
			cfgSaveForm(hwnd, false)
		case idCfgDelete:
			cfgDeleteCurrent(hwnd)
		case idCfgApply:
			if cfgSaveForm(hwnd, true) {
				pEndDialog.Call(uintptr(hwnd), 1)
			}
		case idCfgSample:
			setText(hCfgEx, strings.Join(excludeSample, "\r\n"))
			pSetFocus.Call(uintptr(hCfgEx))
		case idCfgBrowseSrc:
			if d := browseFolderFor(hwnd, "选择输入目录"); d != "" {
				setText(hCfgSrc, d)
			}
			bringToFront(hwnd)
		case idCfgBrowseDst:
			if d := browseFolderFor(hwnd, "选择输出目录"); d != "" {
				setText(hCfgDst, d)
			}
			bringToFront(hwnd)
		case idDlgCancel:
			pEndDialog.Call(uintptr(hwnd), 0)
		default:
			return 0
		}
		return 1

	case wmClose:
		pEndDialog.Call(uintptr(hwnd), 0)
		return 1

	case wmDestroy:
		hCfgDlg, hCfgList = 0, 0
		hCfgName, hCfgSrc, hCfgDst, hCfgEx = 0, 0, 0, 0
		hCfgBrowseSrc, hCfgBrowseDst = 0, 0
	}
	return 0
}

// cfgListInit 建立列表列宽；列宽按控件实际像素宽度分配。
func cfgListInit() {
	if hCfgList == 0 {
		return
	}
	pSendMessageW.Call(uintptr(hCfgList), lvmSetExtendedStyle, lvsExFullRowSelect, lvsExFullRowSelect)
	var rc rect
	pGetClientRect.Call(uintptr(hCfgList), uintptr(unsafe.Pointer(&rc)))
	w := int(rc.right - rc.left)
	if w <= 0 {
		w = sz(560)
	}
	nameW := w * 22 / 100
	dirW := (w - nameW) / 2
	cfgAddColumn(0, nameW, "名称")
	cfgAddColumn(1, dirW, "输入目录")
	cfgAddColumn(2, w-nameW-dirW, "输出目录")
}

func cfgAddColumn(i, width int, title string) {
	p, _ := syscall.UTF16PtrFromString(title)
	col := lvColumn{
		mask:     lvcfText | lvcfWidth | lvcfSubItem,
		fmt:      lvcfmtLeft,
		cx:       int32(width),
		pszText:  p,
		iSubItem: int32(i),
	}
	pSendMessageW.Call(uintptr(hCfgList), lvmInsertColumnW, uintptr(i), uintptr(unsafe.Pointer(&col)))
	runtime.KeepAlive(p)
}

// cfgRefreshList 按配置顺序重建列表，并选中指定名称。
func cfgRefreshList(sel string) {
	if hCfgList == 0 {
		return
	}
	cfgListBusy = true
	pSendMessageW.Call(uintptr(hCfgList), lvmDeleteAllItems, 0, 0)
	for i, p := range cfgDlgCfg.Profiles {
		cfgAddRow(i, p)
	}
	if i, _ := cfgDlgCfg.FindProfile(sel); i >= 0 {
		cfgSelectRow(i)
	}
	cfgListBusy = false
}

func cfgAddRow(i int, p state.Profile) {
	t, _ := syscall.UTF16PtrFromString(p.Name)
	it := lvItem{mask: lvifText, iItem: int32(i), iSubItem: 0, pszText: t}
	pSendMessageW.Call(uintptr(hCfgList), lvmInsertItemW, 0, uintptr(unsafe.Pointer(&it)))
	runtime.KeepAlive(t)
	cfgSetSubItem(i, 1, p.SrcDir)
	cfgSetSubItem(i, 2, p.DstDir)
}

func cfgSetSubItem(row, col int, text string) {
	t, _ := syscall.UTF16PtrFromString(text)
	it := lvItem{
		mask:       lvifText,
		iItem:      int32(row),
		iSubItem:   int32(col),
		pszText:    t,
		cchTextMax: int32(len(text) + 1),
	}
	pSendMessageW.Call(uintptr(hCfgList), lvmSetItemTextW, uintptr(row), uintptr(unsafe.Pointer(&it)))
	runtime.KeepAlive(t)
}

// cfgSelectRow 选中指定行并滚动到可见位置；索引 -1 表示清空选择。
func cfgSelectRow(i int) {
	clear := lvItem{stateMask: lvisSelected | lvisFocused}
	pSendMessageW.Call(uintptr(hCfgList), lvmSetItemState, ^uintptr(0), uintptr(unsafe.Pointer(&clear)))
	if i < 0 {
		return
	}
	it := lvItem{state: lvisSelected | lvisFocused, stateMask: lvisSelected | lvisFocused}
	pSendMessageW.Call(uintptr(hCfgList), lvmSetItemState, uintptr(i), uintptr(unsafe.Pointer(&it)))
	pSendMessageW.Call(uintptr(hCfgList), lvmEnsureVisible, uintptr(i), 0)
}

// cfgSelectCurrent 列表选中项变化时切换表单内容；程序内刷新列表期间忽略。
func cfgSelectCurrent() {
	if cfgListBusy || cfgDlgCfg == nil {
		return
	}
	r, _, _ := pSendMessageW.Call(uintptr(hCfgList), lvmGetNextItem, ^uintptr(0), lvniSelected)
	i := int(r)
	if i < 0 || i >= len(cfgDlgCfg.Profiles) {
		return
	}
	name := cfgDlgCfg.Profiles[i].Name
	if !cfgDlgDirty && strings.EqualFold(name, cfgDlgSel) {
		return
	}
	cfgDlgSel = name
	cfgDlgDirty = false
	cfgFillForm(name)
}

// cfgFillForm 用指定配置填充表单；名称不存在时按新建草稿处理，首次打开可带出主界面目录。
func cfgFillForm(name string) {
	_, p := cfgDlgCfg.FindProfile(name)
	if p == nil {
		src, dst := cfgDraftSrc, cfgDraftDst
		cfgDraftSrc, cfgDraftDst = "", ""
		ex := cfgDlgCfg.ExcludesFor(src, dst)
		if ex == nil {
			ex = excludeSample
		}
		setText(hCfgName, cfgDlgCfg.NextProfileName())
		setText(hCfgSrc, src)
		setText(hCfgDst, dst)
		setText(hCfgEx, strings.Join(ex, "\r\n"))
		return
	}
	setText(hCfgName, p.Name)
	setText(hCfgSrc, p.SrcDir)
	setText(hCfgDst, p.DstDir)
	setText(hCfgEx, strings.Join(cfgDlgCfg.ExcludesFor(p.SrcDir, p.DstDir), "\r\n"))
}

// cfgNewDraft 清空表单进入新建状态，列表取消选中。
func cfgNewDraft() {
	cfgDlgSel = ""
	cfgDlgDirty = true
	cfgDraftSrc, cfgDraftDst = "", ""
	if hCfgList != 0 {
		cfgListBusy = true
		cfgSelectRow(-1)
		cfgListBusy = false
	}
	cfgFillForm("")
	pSetFocus.Call(uintptr(hCfgName))
	pPostMessageW.Call(uintptr(hCfgName), emSetSel, 0, ^uintptr(0))
}

// cfgSaveForm 校验表单并落盘；applying 为真时把该配置设为当前生效配置。
func cfgSaveForm(owner syscall.Handle, applying bool) bool {
	name := strings.TrimSpace(getText(hCfgName))
	src := strings.TrimSpace(getText(hCfgSrc))
	dst := strings.TrimSpace(getText(hCfgDst))
	exText := getText(hCfgEx)

	if name == "" {
		msgBoxOwner(owner, "配置名称不能为空。", mbOk|mbIconError)
		return false
	}
	if i, _ := cfgDlgCfg.FindProfile(name); i >= 0 && !strings.EqualFold(name, cfgDlgSel) {
		msgBoxOwner(owner, "已有同名配置：“"+name+"”，请换一个名称。", mbOk|mbIconError)
		return false
	}
	if src == "" || dst == "" {
		msgBoxOwner(owner, "请填写输入目录和输出目录。", mbOk|mbIconError)
		return false
	}
	if state.SameDir(src, dst) {
		msgBoxOwner(owner, "输入目录和输出目录不能是同一个。", mbOk|mbIconError)
		return false
	}
	// 存下一条指向不存在目录的配置，之后每次选它都会失败，所以先挡住
	for _, p := range []string{src, dst} {
		if !dirExists(p) {
			msgBoxOwner(owner, "目录不存在或不可用：\r\n"+p, mbOk|mbIconError)
			return false
		}
	}
	if err := validateExcludeText(exText); err != nil {
		msgBoxOwner(owner, err.Error(), mbOk|mbIconError)
		return false
	}

	oldName := cfgDlgSel
	oldSrc, oldDst := "", ""
	if _, old := cfgDlgCfg.FindProfile(oldName); old != nil {
		oldSrc, oldDst = old.SrcDir, old.DstDir
	}
	// 保存前把方向摆到人眼前：手输与粘贴不算确认，这一步才是表态的地方。
	// 主界面已按反方向摆好目录时额外提醒：反向那一刻会以另一侧为准覆盖当前侧。
	body := fmt.Sprintf("即将保存配置：%s\r\n\r\n  %s\r\n  （只读）\r\n  ↓\r\n  %s\r\n  （会被镜像覆盖与删除）",
		name, src, dst)
	if applying && reversedFromMain(src, dst) {
		curSrc, curDst := currentDirs()
		body += fmt.Sprintf("\r\n\r\n注意：与主界面当前方向相反\r\n  主界面：%s → %s\r\n  该配置：%s → %s\r\n应用后主界面方向将翻转为配置方向。",
			curSrc, curDst, src, dst)
	}
	body += "\r\n\r\n确认保存吗？"
	if msgBoxOwner(owner, body, mbYesNo|mbIconWarning|mbDefButton2) != idYes {
		return false
	}
	cfgDlgCfg.SetProfile(oldName, state.Profile{Name: name, SrcDir: src, DstDir: dst})
	cfgDlgCfg.MigrateExcludes(oldSrc, oldDst, src, dst, name)
	cfgDlgCfg.SetExcludes(src, dst, splitExcludeLines(exText))
	// 生效方向与配置共存于同一份数据：应用即把方向切到该配置，只有一个真源。
	if applying {
		cfgDlgCfg.SrcDir, cfgDlgCfg.DstDir, cfgDlgCfg.ActiveProfile = src, dst, name
	}
	if err := state.SaveConfig(cfgDlgCfg); err != nil {
		msgBoxOwner(owner, "保存失败："+err.Error(), mbOk|mbIconError)
		return false
	}
	cfgDlgSel = name
	cfgDlgDirty = false
	if applying {
		cfgApplied = appliedProfile{name: name, src: src, dst: dst, ok: true}
	}
	cfgRefreshList(name)
	cfgFillForm(name)
	rebuildProfileMenu(cfgDlgCfg)
	setText(hStatus, "已保存配置："+name)
	return true
}

// cfgDeleteCurrent 删除列表选中的配置；生效项被删时只清空标记，不改主界面目录。
func cfgDeleteCurrent(owner syscall.Handle) {
	name := cfgDlgSel
	if name == "" {
		msgBoxOwner(owner, "请先在列表中选中要删除的配置。", mbOk|mbIconError)
		return
	}
	if msgBoxOwner(owner, "确定删除配置“"+name+"”？\r\n\r\n主界面上的目录不会改变。", mbYesNo|mbIconWarning) != idYes {
		return
	}
	cfgDlgCfg.DeleteProfile(name)
	if err := state.SaveConfig(cfgDlgCfg); err != nil {
		msgBoxOwner(owner, "保存失败："+err.Error(), mbOk|mbIconError)
		bringToFront(owner)
		return
	}
	setText(hStatus, "已删除配置："+name)
	if strings.EqualFold(curProfile, name) {
		curProfile = ""
		setText(hEditSrc, "")
		setText(hEditDst, "")
	}
	rebuildProfileMenu(cfgDlgCfg)
	cfgDlgSel = ""
	if len(cfgDlgCfg.Profiles) > 0 {
		cfgDlgSel = cfgDlgCfg.Profiles[0].Name
	}
	cfgDlgDirty = false
	cfgRefreshList(cfgDlgSel)
	cfgFillForm(cfgDlgSel)
	bringToFront(owner)
}

// buildConfigTemplate 构造配置管理对话框的内存模板（DLGTEMPLATE），
// 列表为 SysListView32，其余控件沿用同一套系统样式。
func buildConfigTemplate() []byte {
	var b []byte
	put16 := func(v uint16) { b = append(b, byte(v), byte(v>>8)) }
	put32 := func(v uint32) { b = append(b, byte(v), byte(v>>8), byte(v>>16), byte(v>>24)) }
	putText := func(s string) {
		u, err := syscall.UTF16FromString(s)
		if err != nil {
			u = []uint16{0}
		}
		for _, c := range u {
			b = append(b, byte(c), byte(c>>8))
		}
	}
	align4 := func() {
		for len(b)%4 != 0 {
			b = append(b, 0)
		}
	}

	put32(dsSetFont | dsModalFrame | wsPopup | wsCaption | wsSysMenu)
	put32(0)
	put16(19)
	put16(0)
	put16(0)
	put16(400)
	put16(306)
	put16(0)
	put16(0)
	putText("配置管理")
	put16(9)
	putText("Segoe UI")

	// 系统控件用原子类名；列表视图用类名字符串
	item := func(style uint32, x, y, cx, cy int16, id uint16, class uint16, text string) {
		align4()
		put32(style)
		put32(0)
		put16(uint16(x))
		put16(uint16(y))
		put16(uint16(cx))
		put16(uint16(cy))
		put16(id)
		put16(0xFFFF)
		put16(class)
		putText(text)
		put16(0)
	}
	itemClass := func(style uint32, x, y, cx, cy int16, id uint16, class, text string) {
		align4()
		put32(style)
		put32(0)
		put16(uint16(x))
		put16(uint16(y))
		put16(uint16(cx))
		put16(uint16(cy))
		put16(id)
		putText(class)
		putText(text)
		put16(0)
	}

	itemClass(wsChild|wsVisible|wsTabStop|wsBorder|lvsReport|lvsSingleSel|lvsShowSelAlways,
		8, 6, 384, 104, idCfgList, "SysListView32", "")

	item(wsChild|wsVisible, 8, 116, 28, 9, 0xFFFF, atomStatic, "名称:")
	item(wsChild|wsVisible|wsTabStop|wsBorder|esAutohscroll, 40, 114, 168, 14, idCfgName, atomEdit, "")

	item(wsChild|wsVisible, 8, 136, 34, 9, 0xFFFF, atomStatic, "输入目录:")
	item(wsChild|wsVisible|wsTabStop|wsBorder|esAutohscroll, 46, 134, 298, 14, idCfgSrc, atomEdit, "")
	item(wsChild|wsVisible|wsTabStop|bsPushbutton, 348, 134, 44, 14, idCfgBrowseSrc, atomButton, "浏览…")

	item(wsChild|wsVisible, 8, 156, 34, 9, 0xFFFF, atomStatic, "输出目录:")
	item(wsChild|wsVisible|wsTabStop|wsBorder|esAutohscroll, 46, 154, 298, 14, idCfgDst, atomEdit, "")
	item(wsChild|wsVisible|wsTabStop|bsPushbutton, 348, 154, 44, 14, idCfgBrowseDst, atomButton, "浏览…")

	item(wsChild|wsVisible, 8, 176, 40, 9, 0xFFFF, atomStatic, "排除列表:")
	item(wsChild|wsVisible|wsTabStop|wsBorder|wsVScroll|esMultiline|esAutovscroll|esWantReturn,
		8, 186, 384, 56, idCfgEx, atomEdit, "")
	item(wsChild|wsVisible|wsTabStop|bsPushbutton, 8, 246, 56, 14, idCfgSample, atomButton, "填入示例")
	item(wsChild|wsVisible, 8, 264, 384, 8, 0xFFFF, atomStatic, `每行一条；\ 为分隔符；行首 \ 锚定根目录；行尾 \ 表示整个目录`)
	item(wsChild|wsVisible, 8, 274, 384, 8, 0xFFFF, atomStatic, "通配符：* 匹配不含分隔符的任意字符，? 匹配单个字符；同一对目录的规则在多个配置间共用")

	item(wsChild|wsVisible|wsTabStop|bsPushbutton, 8, 288, 52, 15, idCfgNew, atomButton, "新建")
	item(wsChild|wsVisible|wsTabStop|bsDefPushbutton, 64, 288, 52, 15, idCfgSave, atomButton, "保存")
	item(wsChild|wsVisible|wsTabStop|bsPushbutton, 120, 288, 52, 15, idCfgDelete, atomButton, "删除")
	item(wsChild|wsVisible|wsTabStop|bsPushbutton, 240, 288, 76, 15, idCfgApply, atomButton, "应用并关闭")
	item(wsChild|wsVisible|wsTabStop|bsPushbutton, 324, 288, 52, 15, idDlgCancel, atomButton, "关闭")
	align4()
	return b
}

func flushUI() {
	mu.Lock()
	events := logQueue
	logQueue = nil
	cur, total, known := progCur, progTotal, progKnown
	fin, code := finished, exitCode
	wasCancelled := cancelled
	ph := runPhase
	start := runStart
	mu.Unlock()

	appendLogEvents(events)

	if known && total > 0 && running {
		pSendMessageW.Call(uintptr(hProgress), pbmSetMarquee, 0, 0)
		pSendMessageW.Call(uintptr(hProgress), pbmSetRange32, 0, uintptr(total))
		pSendMessageW.Call(uintptr(hProgress), pbmSetPos, uintptr(cur), 0)
		if ph == phaseCalc {
			setText(hStatus, "正在计算文件哈希…")
		} else {
			setText(hStatus, fmt.Sprintf("正在处理 %d / %d 个文件", cur, total))
		}
	}

	if fin && running {
		running = false
		proc = nil
		setRunningUI(false)
		pSendMessageW.Call(uintptr(hProgress), pbmSetMarquee, 0, 0)
		// 结束时把进度条停在“成功满格 / 中止清零”，避免停在运行中的文件计数上
		pSendMessageW.Call(uintptr(hProgress), pbmSetRange32, 0, 100)
		done := uintptr(0)
		if code == 0 && !wasCancelled {
			done = 100
		}
		pSendMessageW.Call(uintptr(hProgress), pbmSetPos, done, 0)
		joined := strings.Join(runLog, "\n")
		elapsed := time.Since(start).Truncate(time.Second)
		appendLogFile(fmt.Sprintf("===== 结束：退出码 %d，耗时 %s =====", code, elapsed))
		if wasCancelled {
			setText(hStatus, "已取消，未写入任何文件")
		} else if code == 0 {
			if m := mirror.ResultPattern.FindStringSubmatch(joined); m != nil {
				if m[1] != "" {
					setText(hStatus, fmt.Sprintf("测试比对：需改动 %s 个文件、删除 %s 个；读取 %s，预计需写入 %s（未改动数据），耗时 %s", m[3], m[4], m[5], m[6], elapsed))
				} else {
					setText(hStatus, fmt.Sprintf("完成：改动 %s 个文件、删除 %s 个；读取 %s，写入 %s，耗时 %s", m[3], m[4], m[5], m[6], elapsed))
				}
			} else if strings.Contains(joined, "未改动任何数据") {
				setText(hStatus, fmt.Sprintf("测试比对：没有需要同步的内容，耗时 %s", elapsed))
			} else if strings.Contains(joined, "已是最新") {
				setText(hStatus, fmt.Sprintf("已是最新，没有需要同步的内容，耗时 %s", elapsed))
			} else {
				setText(hStatus, fmt.Sprintf("完成，耗时 %s", elapsed))
			}
		} else {
			if hint := massDeleteHint(joined); hint != "" && !lastMass {
				// 数量与上限从 CLI 错误行提取后按界面语义重排；命令行开关建议不进弹窗
				body := "本次要删除的文件数超过安全上限，同步已中止，未写入任何文件。\r\n\r\n"
				if m := massDeleteNumbersPattern.FindStringSubmatch(hint); m != nil {
					body += fmt.Sprintf("本次将删除 %s 个文件，超过安全上限 %s。\r\n", m[1], m[2])
				}
				body += "请先确认输入、输出目录没有填反。确认后将继续执行删除。\r\n\r\n确认继续吗？"
				if msgBox(body, mbYesNo|mbIconWarning|mbDefButton2) == idYes {
					startRun(lastDry, lastVerify, lastFull, lastForce, true)
					return
				}
			}
			if !lastDry && !lastForce && (lockExists(lastSrc) || lockExists(lastDst)) {
				var body strings.Builder
				body.WriteString("同步失败，且目录锁仍然存在：\r\n\r\n")
				for _, d := range []string{lastSrc, lastDst} {
					if lockExists(d) {
						body.WriteString(filepath.Join(state.Dir(d), "lock"))
						body.WriteString("\r\n")
					}
				}
				body.WriteString("\r\n请先关闭其它窗口，确认没有同步在运行，再选择「是」接管锁并重试；\r\n")
				body.WriteString("不确定时请选「否」，等确认后再手动重试。")
				if msgBox(body.String(), mbYesNo|mbIconWarning|mbDefButton2) == idYes {
					startRun(lastDry, lastVerify, lastFull, true, lastMass)
					return
				}
			}
			setText(hStatus, fmt.Sprintf("失败（退出码 %d），耗时 %s，详见日志", code, elapsed))
		}
	}
}

// ---------- 界面构建 ----------

func onCreate() {
	fh := -int(12.0*scale + 0.5) // 9pt @ 96dpi = 12px
	face := u16("Segoe UI")
	h, _, _ := pCreateFontW.Call(uintptr(fh), 0, 0, 0, 400, 0, 0, 0, 1, 0, 0, 5, 0, uintptr(unsafe.Pointer(face)))
	uiFont = syscall.Handle(h)

	// 日志区按像素排版：制表位与文件名省略都要用这个字体度量
	hMeasureDC, _, _ = pCreateCompatDC.Call(0)
	if hMeasureDC != 0 {
		pSelectObject.Call(hMeasureDC, uintptr(uiFont))
	}

	label := func(text string, x, y, w int) {
		create("STATIC", text, wsChild|wsVisible, x, y, w, 22, 0)
	}

	label("输入目录", 16, 18, 74)
	hEditSrc = create("EDIT", "", wsChild|wsVisible|wsTabStop|wsBorder|esAutohscroll, 96, 16, 544, 26, idEditSrc)
	hBtnBrowseSrc = create("BUTTON", "浏览…", wsChild|wsVisible|wsTabStop|bsPushbutton, 648, 16, 56, 26, idBSrc)

	label("输出目录", 16, 52, 74)
	hEditDst = create("EDIT", "", wsChild|wsVisible|wsTabStop|wsBorder|esAutohscroll, 96, 50, 544, 26, idEditDst)
	hBtnBrowseDst = create("BUTTON", "浏览…", wsChild|wsVisible|wsTabStop|bsPushbutton, 648, 50, 56, 26, idBDst)

	hChkVerify = create("BUTTON", "写入后复读校验", wsChild|wsVisible|wsTabStop|bsAutoCheckbox, 96, 86, 124, 22, idChkVer)
	hChkFull = create("BUTTON", "忽略修改时间，全量比对", wsChild|wsVisible|wsTabStop|bsAutoCheckbox, 236, 86, 180, 22, idChkFull)
	pSendMessageW.Call(uintptr(hChkVerify), bmSetCheck, 1, 0) // 复读校验默认勾选

	hBtnDry = create("BUTTON", "测试比对（只读）", wsChild|wsVisible|wsTabStop|bsPushbutton, 96, 116, 140, 30, idDry)
	hBtnSync = create("BUTTON", "开始同步", wsChild|wsVisible|wsTabStop|bsPushbutton, 246, 116, 140, 30, idSync)
	hBtnCancel = create("BUTTON", "取消", wsChild|wsVisible|wsTabStop|bsPushbutton, 396, 116, 76, 30, idCancel)
	hBtnCfgMgr = create("BUTTON", "配置管理…", wsChild|wsVisible|wsTabStop|bsPushbutton, 656, 116, 120, 30, idCfgMgr)

	hProgress = create("msctls_progress32", "", wsChild|wsVisible|pbsSmooth|pbsMarquee, 96, 156, 680, 16, idProg)
	pSendMessageW.Call(uintptr(hProgress), pbmSetRange32, 0, 100)

	label("日志", 16, 186, 60)
	// 版本号与命令行共用同一常量
	create("STATIC", "版本 "+version.Version, wsChild|wsVisible|ssRight, 664, 186, 112, 22, 0)
	hLog = create("EDIT", "",
		wsChild|wsVisible|wsBorder|wsVScroll|esMultiline|esAutovscroll|esAutohscroll|esReadonly,
		16, 208, 760, 292, idLog)
	pSendMessageW.Call(uintptr(hLog), emSetLimitTxt, 2000000, 0)
	setupLogColumns()

	create("STATIC", "提示：先在「配置」菜单选择一条配置，再开始同步；同步只写输出目录，不会改动输入目录。",
		wsChild|wsVisible, 16, 510, 760, 20, 0)

	// 状态栏贴住窗口底边：先画边框条，再画文字，避免文字背景盖住边框
	create("STATIC", "", wsChild|wsVisible|ssSunken, 0, 544, 728, 22, 0)
	hStatus = create("STATIC", "准备就绪", wsChild|wsVisible|ssCenterImage, 8, 545, 776, 20, idStatus)

	enable(hBtnCancel, false)

	cfg, _ := state.LoadConfig()
	if cfg != nil {
		// 旧版配置补一条“默认”；尚无排除规则的目录对填入示例规则
		changed := cfg.EnsureProfile()
		if seedExcludes(cfg) {
			changed = true
		}
		if changed {
			_ = state.SaveConfig(cfg)
		}
	}
	rebuildProfileMenu(cfg)
	// 不记忆上次选中的配置：启动时目录框为空，方向必须由人选一次
	setText(hStatus, "请先从「配置」菜单选择一条配置")
	pSetTimer.Call(uintptr(mainHwnd), timerID, 120, 0)
}

// dirExists 判断路径是否为仍存在的目录。
func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func wndProc(hwnd syscall.Handle, m uint32, wParam, lParam uintptr) uintptr {
	switch m {
	case wmCreate:
		mainHwnd = hwnd
		onCreate()
		return 0

	case wmCommand:
		id := int(wParam & 0xFFFF)
		if id >= idProfileBase {
			applyProfileByIndex(id - idProfileBase)
			return 0
		}
		switch id {
		case idBSrc:
			if d := browseFolder("选择输入目录"); d != "" {
				setText(hEditSrc, d)
			}
			bringToFront(mainHwnd)
		case idBDst:
			if d := browseFolder("选择输出目录"); d != "" {
				setText(hEditDst, d)
			}
			bringToFront(mainHwnd)
		case idSync, idDry:
			if running {
				return 0
			}
			v, _, _ := pSendMessageW.Call(uintptr(hChkVerify), bmGetCheck, 0, 0)
			f, _, _ := pSendMessageW.Call(uintptr(hChkFull), bmGetCheck, 0, 0)
			verify := v != 0
			full := f != 0
			startRun(wParam&0xFFFF == idDry, verify, full, false, false)
		case idCancel:
			if running && proc != nil && proc.Process != nil {
				if msgBox("正在同步，确定要中止吗？\r\n\r\n已写入的部分不会回滚，重新运行会接着补齐。",
					mbYesNo|mbIconError) == idYes {
					_ = proc.Process.Kill()
					setText(hStatus, "正在中止…")
				}
			}
		case idCfgMgr:
			openConfigDialog()
		case idOpen:
			openFolder(strings.TrimSpace(getText(hEditDst)))
		case idOpenSrc:
			openFolder(strings.TrimSpace(getText(hEditSrc)))
		case idOpenLogs:
			openLogDir()
		}
		return 0

	case wmTimer:
		flushUI()
		return 0

	case wmBringFront:
		// 由后台线程在确认框关闭后投递，前台激活只能在界面线程做
		bringToFront(mainHwnd)
		return 0

	case wmClose:
		mu.Lock()
		isRunning := running
		mu.Unlock()
		if isRunning {
			if msgBox("同步尚未结束，确定退出吗？", mbYesNo|mbIconError) != idYes {
				return 0
			}
			if proc != nil && proc.Process != nil {
				_ = proc.Process.Kill()
			}
		}
		pKillTimer.Call(uintptr(hwnd), timerID)
		pDestroyWindow.Call(uintptr(hwnd))
		return 0

	case wmDestroy:
		if hMeasureDC != 0 {
			pDeleteDC.Call(hMeasureDC)
			hMeasureDC = 0
		}
		if uiFont != 0 {
			pDeleteObject.Call(uintptr(uiFont))
		}
		pPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := pDefWindowProcW.Call(uintptr(hwnd), uintptr(m), wParam, lParam)
	return r
}

func initDPI() {
	if r, _, _ := pSetDPIAwarenessCtx.Call(^uintptr(3)); r == 0 { // PER_MONITOR_AWARE_V2
		pSetProcessDPIAware.Call()
	}
	dpi := 96
	if r, _, _ := pGetDpiForSystem.Call(); r > 0 {
		dpi = int(r)
	}
	scale = float64(dpi) / 96.0
}

func main() {
	// 窗口与消息循环必须始终在同一个 OS 线程上，否则 GetMessage 会收不到本窗口的消息
	runtime.LockOSThread()

	// 日志文件在窗口创建前打开：越早接管，越不会漏掉启动阶段的输出
	logSink = openLogFile(time.Now())
	defer logSink.close()
	if logSink != nil {
		appendLogFile(fmt.Sprintf("===== %s  启动 blocksync %s =====", time.Now().Format("2006-01-02 15:04:05"), version.Version))
	}

	initDPI()

	hi, _, _ := kernel32.NewProc("GetModuleHandleW").Call(0)
	hInstance = syscall.Handle(hi)
	cursor, _, _ := pLoadCursorW.Call(0, 32512) // IDC_ARROW

	className := u16("blocksyncUIWindow")
	title := u16("blocksync - 文件增量同步 " + version.Version)

	cb := syscall.NewCallback(wndProc)
	wc := wndClassEx{
		cbSize:        uint32(unsafe.Sizeof(wndClassEx{})),
		lpfnWndProc:   cb,
		hInstance:     syscall.Handle(hInstance),
		hCursor:       syscall.Handle(cursor),
		hbrBackground: 16, // COLOR_BTNFACE + 1
		lpszClassName: className,
	}
	pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	const style = 0x00C00000 | 0x00080000 | 0x00020000 | 0x02000000 // CAPTION|SYSMENU|MINIMIZEBOX|CLIPCHILDREN
	r := rect{0, 0, int32(sz(792)), int32(sz(566))}
	pAdjustWindowRectEx.Call(uintptr(unsafe.Pointer(&r)), uintptr(style), 1, 0) // bMenu=TRUE 计入菜单栏高度
	wide, high := int(r.right-r.left), int(r.bottom-r.top)

	scrW, _, _ := pGetSystemMetrics.Call(0)
	scrH, _, _ := pGetSystemMetrics.Call(1)
	x := (int(scrW) - wide) / 2
	y := (int(scrH) - high) / 2
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}

	hMenu := buildMenu()
	hwnd, _, _ := pCreateWindowExW.Call(0,
		uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(title)),
		uintptr(style), uintptr(x), uintptr(y), uintptr(wide), uintptr(high),
		0, uintptr(hMenu), uintptr(hInstance), 0)
	mainHwnd = syscall.Handle(hwnd)
	if mainHwnd == 0 {
		msgBox("创建窗口失败", mbOk|mbIconError)
		return
	}
	pShowWindow.Call(uintptr(mainHwnd), swShow)
	pUpdateWindow.Call(uintptr(mainHwnd))

	var m msgT
	for {
		ret, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		pDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}

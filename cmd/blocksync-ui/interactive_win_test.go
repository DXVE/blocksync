//go:build windows

package main

import (
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"blocksync/internal/state"
)

const (
	msgBoxOK = 1
	msgBoxNo = 7
)

var (
	pFindWindowW   = user32.NewProc("FindWindowW")
	pFindWindowExW = user32.NewProc("FindWindowExW")
	pPeekMessageW  = user32.NewProc("PeekMessageW")
)

// drainMessages 清空本线程消息队列；销毁窗口时 wndProc 会 PostQuitMessage，
// 残留的 WM_QUIT 会让下一个用例的消息框刚创建就退出。
func drainMessages() {
	var m msgT
	for {
		r, _, _ := pPeekMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0, 1)
		if r == 0 {
			return
		}
	}
}

// createMainWindowForTest 在当前 OS 线程上创建真实主窗口（含全部控件），返回窗口句柄。
func createMainWindowForTest(t *testing.T) syscall.Handle {
	t.Helper()
	runtime.LockOSThread()
	initDPI()
	hInst, _, _ := kernel32.NewProc("GetModuleHandleW").Call(0)
	hInstance = syscall.Handle(hInst)
	className := u16("blocksyncUITestWindow")
	title := u16("blocksync-ui-test")
	cb := syscall.NewCallback(wndProc)
	wc := wndClassEx{
		cbSize:        uint32(unsafe.Sizeof(wndClassEx{})),
		lpfnWndProc:   cb,
		hInstance:     syscall.Handle(hInst),
		hbrBackground: 16,
		lpszClassName: className,
	}
	// 类已由上一个用例注册时注册会失败，沿用已有注册即可
	pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	const style = 0x00C00000 | 0x00080000 | 0x00020000 | 0x02000000
	hwnd, _, _ := pCreateWindowExW.Call(0,
		uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(title)),
		uintptr(style), 0, 0, uintptr(sz(792)), uintptr(sz(566)), 0, 0, uintptr(hInst), 0)
	if hwnd == 0 {
		runtime.UnlockOSThread()
		t.Skip("无法创建主窗口")
	}
	return syscall.Handle(hwnd)
}

// closeMainWindowForTest 销毁窗口并清理跨用例的全局状态。
func closeMainWindowForTest(hwnd syscall.Handle) {
	pDestroyWindow.Call(uintptr(hwnd))
	drainMessages()
	mainHwnd = 0
	curProfile = ""
	proc = nil
	running = false
	hEditSrc, hEditDst = 0, 0
	hBtnSync, hBtnDry, hBtnCancel = 0, 0, 0
	hChkVerify, hChkFull = 0, 0
	hStatus, hProgress, hLog = 0, 0, 0
	hBtnCfgMgr, hBtnBrowseSrc, hBtnBrowseDst = 0, 0, 0
	runtime.UnlockOSThread()
}

// answerNextDialogs 在后台等待 msgBox 弹窗，读出正文后点击指定按钮（cmd 为按钮 ID）；最多应答 want 个。
func answerNextDialogs(t *testing.T, want int, cmd uintptr) <-chan []string {
	t.Helper()
	ch := make(chan []string, 1)
	go func() {
		var texts []string
		deadline := time.Now().Add(10 * time.Second)
		cls, _ := syscall.UTF16PtrFromString("#32770")
		title, _ := syscall.UTF16PtrFromString("blocksync")
		static, _ := syscall.UTF16PtrFromString("Static")
		empty := 0
		for len(texts) < want && time.Now().Before(deadline) {
			h, _, _ := pFindWindowW.Call(uintptr(unsafe.Pointer(cls)), uintptr(unsafe.Pointer(title)))
			if h == 0 {
				h, _, _ = pFindWindowW.Call(uintptr(unsafe.Pointer(cls)), 0)
			}
			if h == 0 {
				time.Sleep(5 * time.Millisecond)
				continue
			}
			text := ""
			if ctrl, _, _ := pGetDlgItem.Call(h, 0xFFFF); ctrl != 0 {
				text = getText(syscall.Handle(ctrl))
			}
			if text == "" {
				if ctrl, _, _ := pFindWindowExW.Call(h, 0, uintptr(unsafe.Pointer(static)), 0); ctrl != 0 {
					text = getText(syscall.Handle(ctrl))
				}
			}
			if text == "" {
				// 控件还没就绪时再等几轮；仍读不到也要关掉弹窗，避免用例挂死
				empty++
				if empty < 50 {
					time.Sleep(5 * time.Millisecond)
					continue
				}
				text = "（正文读取失败）"
			}
			t.Logf("弹窗正文：%s", text)
			texts = append(texts, text)
			// EndDialog 以指定返回值结束消息框：MB_OK 用 IDOK，MB_YESNO 用 IDNO
			pEndDialog.Call(h, cmd)
		}
		ch <- texts
	}()
	return ch
}

// seedProfile 写入一条配置，供主窗口启动时读取。
func seedProfile(t *testing.T, name, src, dst string) {
	t.Helper()
	cfg := &state.Config{Profiles: []state.Profile{{Name: name, SrcDir: src, DstDir: dst}}}
	if err := state.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
}

// 交互回归：点击「开始同步」时，界面方向与选中配置不一致必须在弹窗处拒绝，且不启动子进程。
func TestInteractiveSyncClickRejectsDirectionMismatch(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	seedProfile(t, "备份", `S:\src`, `C:\dst`)

	hwnd := createMainWindowForTest(t)
	defer closeMainWindowForTest(hwnd)

	curProfile = "备份"
	setText(hEditSrc, `C:\dst`)
	setText(hEditDst, `S:\src`)

	answers := answerNextDialogs(t, 1, msgBoxOK)
	pSendMessageW.Call(uintptr(hwnd), wmCommand, uintptr(idSync), 0)
	got := <-answers
	if len(got) != 1 || !strings.Contains(got[0], "方向与配置不一致") {
		t.Fatalf("方向不一致时应弹窗拒绝，实际弹窗：%v", got)
	}
	if proc != nil || running {
		t.Fatal("被拒绝的点击不应启动子进程")
	}
}

// 交互回归：方向一致时点击「开始同步」，方向卡必须展示配置与两侧目录；选「否」不得启动子进程。
func TestInteractiveSyncClickShowsDirectionCard(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	seedProfile(t, "备份", `S:\src`, `C:\dst`)

	hwnd := createMainWindowForTest(t)
	defer closeMainWindowForTest(hwnd)

	curProfile = "备份"
	setText(hEditSrc, `S:\src`)
	setText(hEditDst, `C:\dst`)

	answers := answerNextDialogs(t, 1, msgBoxNo)
	pSendMessageW.Call(uintptr(hwnd), wmCommand, uintptr(idSync), 0)
	got := <-answers
	for _, want := range []string{"配置：备份", "只读", "镜像覆盖", "确认开始同步吗？"} {
		if len(got) != 1 || !strings.Contains(got[0], want) {
			t.Fatalf("方向卡缺少 %q，实际弹窗：%v", want, got)
		}
	}
	if proc != nil || running {
		t.Fatal("在方向卡选择「否」不应启动子进程")
	}
}

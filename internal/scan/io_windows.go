//go:build windows

package scan

import (
	"context"
	"os"
	"runtime"
	"sync"
	"syscall"
	"time"
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")

	procOpenThread       = kernel32.NewProc("OpenThread")
	procGetCurrentThread = kernel32.NewProc("GetCurrentThreadId")
	procCancelSyncIO     = kernel32.NewProc("CancelSynchronousIo")
	procGetDriveTypeW    = kernel32.NewProc("GetDriveTypeW")
)

// threadTerminate 是 CancelSynchronousIo 对目标线程句柄要求的访问权。
const threadTerminate = 0x0001

// fileFlagSequentialScan 对应 FILE_FLAG_SEQUENTIAL_SCAN，提示系统顺序预读。
const fileFlagSequentialScan = 0x08000000

// openPlatformFile 用 CreateFile 打开文件；sequential 为真时附加顺序访问提示。
func openPlatformFile(name string, flag int, perm os.FileMode, sequential bool) (*os.File, error) {
	p, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	access := uint32(syscall.GENERIC_READ)
	switch flag & 3 {
	case os.O_WRONLY:
		access = syscall.GENERIC_WRITE
	case os.O_RDWR:
		access = syscall.GENERIC_READ | syscall.GENERIC_WRITE
	}
	disp := uint32(syscall.OPEN_EXISTING)
	if flag&os.O_CREATE != 0 {
		switch {
		case flag&os.O_TRUNC != 0:
			disp = syscall.CREATE_ALWAYS
		case flag&os.O_EXCL != 0:
			disp = syscall.CREATE_NEW
		default:
			disp = syscall.OPEN_ALWAYS
		}
	} else if flag&os.O_TRUNC != 0 {
		disp = syscall.TRUNCATE_EXISTING
	}
	attrs := uint32(syscall.FILE_ATTRIBUTE_NORMAL)
	if sequential {
		attrs |= fileFlagSequentialScan
	}
	h, err := syscall.CreateFile(p, access,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, disp, attrs, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	return os.NewFile(uintptr(h), name), nil
}

// openPlatformFileLocked 以读写方式打开并只共享读权限，阻止其他进程写入或删除。
func openPlatformFileLocked(name string, flag int, perm os.FileMode) (*os.File, error) {
	p, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE,
		syscall.FILE_SHARE_READ, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	return os.NewFile(uintptr(h), name), nil
}

// runIO 在独立 OS 线程上执行阻塞 I/O：线程被 goroutine 锁定，
// 看门狗在 ctx 取消或单次超时后调用 CancelSynchronousIo 中断该线程上的阻塞调用。
func runIO(ctx context.Context, op func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	tid, _, _ := procGetCurrentThread.Call()
	th, _, _ := procOpenThread.Call(threadTerminate, 0, tid)
	if th == 0 {
		// 拿不到线程句柄时退化为普通阻塞调用，不阻断正常同步
		return op()
	}
	defer syscall.CloseHandle(syscall.Handle(th))

	var (
		mu        sync.Mutex
		callbacks sync.WaitGroup
		finished  bool
		timedOut  bool
		canceled  bool
	)
	trigger := func(timeout bool) {
		mu.Lock()
		if finished {
			mu.Unlock()
			return
		}
		callbacks.Add(1)
		mu.Unlock()
		defer callbacks.Done()
		mu.Lock()
		if finished {
			mu.Unlock()
			return
		}
		if timeout {
			timedOut = true
		} else {
			canceled = true
		}
		mu.Unlock()
		procCancelSyncIO.Call(th)
	}
	timer := time.AfterFunc(ioTimeout, func() { trigger(true) })
	stopCtx := context.AfterFunc(ctx, func() { trigger(false) })
	opErr := op()
	mu.Lock()
	finished = true
	mu.Unlock()
	timer.Stop()
	stopCtx()
	// 必须等取消回调退出后再解锁线程，避免它中断该线程上的后续 I/O。
	callbacks.Wait()
	if timedOut {
		if opErr == nil {
			return nil
		}
		return stalledError()
	}
	if canceled {
		return ctx.Err()
	}
	return opErr
}

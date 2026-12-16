//go:build windows

package scan

import (
	"context"
	"runtime"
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

	stop := make(chan struct{})
	triggered := make(chan bool, 1)
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		timer := time.NewTimer(ioTimeout)
		defer timer.Stop()
		select {
		case <-stop:
		case <-ctx.Done():
			procCancelSyncIO.Call(th)
			triggered <- false
		case <-timer.C:
			procCancelSyncIO.Call(th)
			triggered <- true
		}
	}()
	opErr := op()
	close(stop)
	// 必须等看门狗退出后再解锁线程，避免它去取消该线程上后续的其他 I/O
	<-watcherDone
	select {
	case isTimeout := <-triggered:
		if isTimeout {
			if opErr == nil {
				return nil
			}
			return stalledError()
		}
		return ctx.Err()
	default:
		return opErr
	}
}

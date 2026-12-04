//go:build windows

// 只读占用：以「只共享读」的共享模式打开目录下的数据文件并持有句柄。
// 占用期间任何进程以写、删除或改名方式打开同一文件都会被系统拒绝；
// 进程退出时句柄随之释放，不修改文件系统上的任何属性。
package mirror

import (
	"io/fs"
	"path/filepath"
	"strings"
	"syscall"
)

// shareReadOnly 只允许其他句柄以读方式共享，不含写与删除。
const shareReadOnly = 0x00000001

// heldHandles 持有已占用的句柄，直到 Release 或进程退出。
var heldHandles []syscall.Handle

// Hold 遍历 dir 下的数据文件并逐个只读占用，跳过 .blocksync 状态目录。
// 因被其他程序占用而打不开的文件计入 skipped，不中断遍历。
func Hold(dir string) (held, skipped int, err error) {
	root := filepath.Clean(dir)
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			skipped++
			return nil
		}
		if d.IsDir() {
			if !strings.EqualFold(p, root) && strings.EqualFold(d.Name(), ".blocksync") {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		h, openErr := openSharedRead(p)
		if openErr != nil {
			skipped++
			return nil
		}
		heldHandles = append(heldHandles, h)
		held++
		return nil
	})
	return held, skipped, err
}

// Release 关闭全部已持有的句柄，解除只读占用。
func Release() {
	for _, h := range heldHandles {
		_ = syscall.CloseHandle(h)
	}
	heldHandles = nil
}

// openSharedRead 以只读访问、只共享读的方式打开文件。
func openSharedRead(p string) (syscall.Handle, error) {
	u, err := syscall.UTF16PtrFromString(p)
	if err != nil {
		return syscall.InvalidHandle, err
	}
	return syscall.CreateFile(u, syscall.GENERIC_READ, shareReadOnly, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
}

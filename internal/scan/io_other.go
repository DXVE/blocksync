//go:build !windows

package scan

import (
	"context"
	"os"
)

// runIO 在非 Windows 平台只响应取消，不做单次超时中断。
func runIO(ctx context.Context, op func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return op()
}

func openPlatformFile(name string, flag int, perm os.FileMode, sequential bool) (*os.File, error) {
	return os.OpenFile(name, flag, perm)
}

func openPlatformFileLocked(name string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(name, flag, perm)
}

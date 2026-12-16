//go:build !windows

package scan

import "context"

// runIO 在非 Windows 平台只响应取消，不做单次超时中断。
func runIO(ctx context.Context, op func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return op()
}

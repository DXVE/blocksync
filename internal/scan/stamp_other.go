//go:build !windows

package scan

import (
	"context"
	"os"
	"time"
)

// ChangeStamp 非 Windows 平台不提供变更凭据。
func (f *File) ChangeStamp() ChangeStamp { return ChangeStamp{} }

// QueryChangeStamp 非 Windows 平台不提供变更凭据。
func QueryChangeStamp(ctx context.Context, path string) ChangeStamp { return ChangeStamp{} }

// SetModTime 在已打开的句柄上还原修改时间；非 Windows 平台直接按路径设置。
func (f *File) SetModTime(t time.Time) error {
	if f.name == "" {
		return nil
	}
	return os.Chtimes(f.name, t, t)
}

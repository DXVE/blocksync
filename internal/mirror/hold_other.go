//go:build !windows

// 非 Windows 平台没有「只共享读」的强制语义，只读占用退化为不占用。
package mirror

// Hold 在非 Windows 平台不做任何占用。
func Hold(dir string) (held, skipped int, err error) { return 0, 0, nil }

// Release 在非 Windows 平台无需释放。
func Release() {}

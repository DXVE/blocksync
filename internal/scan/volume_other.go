//go:build !windows

package scan

// WorkersFor 在非 Windows 平台不区分介质类型，按显式值或 CPU 核数返回。
func WorkersFor(path string, n int) int {
	if n > 0 {
		return n
	}
	return Workers(0)
}

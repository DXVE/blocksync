//go:build !windows

package scan

// ioConcurrencyFor 在非 Windows 平台不限顺序介质，在途读取数不超过四个。
func ioConcurrencyFor(path string, workers int) int {
	if workers <= 1 {
		return 1
	}
	if workers > 4 {
		return 4
	}
	return workers
}

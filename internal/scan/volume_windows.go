//go:build windows

package scan

import (
	"encoding/binary"
	"path/filepath"
	"syscall"
	"unsafe"
)

const (
	driveRemovable            = 2
	ioctlStorageQueryProperty = 0x002D1400
	busTypeUsb                = 7
)

// WorkersFor 返回访问 path 时的 I/O 并发数：显式指定的 n 原样采用，
// 未指定且位于 USB/可移动卷时固定为 1，其余等于 CPU 核数。
func WorkersFor(path string, n int) int {
	if n > 0 {
		return n
	}
	if isUSBOrRemovable(path) {
		return 1
	}
	return Workers(0)
}

// isUSBOrRemovable 判断 path 所在卷是否可移动磁盘或 USB 总线设备。
func isUSBOrRemovable(path string) bool {
	vol := filepath.VolumeName(path)
	if vol == "" {
		return false
	}
	root, err := syscall.UTF16PtrFromString(vol + "\\")
	if err != nil {
		return false
	}
	if dt, _, _ := procGetDriveTypeW.Call(uintptr(unsafe.Pointer(root))); dt == driveRemovable {
		return true
	}
	dev, err := syscall.UTF16PtrFromString("\\\\.\\" + vol)
	if err != nil {
		return false
	}
	h, err := syscall.CreateFile(dev, 0, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE, nil, syscall.OPEN_EXISTING, 0, 0)
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	var query [12]byte // STORAGE_PROPERTY_QUERY：StorageDeviceProperty=0，PropertyStandardQuery=0
	var out [1024]byte
	var ret uint32
	if err := syscall.DeviceIoControl(h, ioctlStorageQueryProperty,
		&query[0], uint32(len(query)), &out[0], uint32(len(out)), &ret, nil); err != nil {
		return false
	}
	// STORAGE_DEVICE_DESCRIPTOR 偏移 28 为 BusType（DWORD），USB 总线值为 7
	return ret >= 32 && binary.LittleEndian.Uint32(out[28:32]) == busTypeUsb
}

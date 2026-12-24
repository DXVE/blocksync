//go:build windows

package scan

import (
	"encoding/binary"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

const (
	driveRemovable                   = 2
	ioctlStorageQueryProperty        = 0x002D1400
	storageDeviceProperty            = 0
	storageDeviceSeekPenaltyProperty = 7
	busTypeUsb                       = 7
)

var sequentialVolumeCache sync.Map

// ioConcurrencyFor 返回读取 path 时的在途读请求数：顺序介质固定为一个，其余最多四个。
func ioConcurrencyFor(path string, workers int) int {
	if workers <= 1 {
		return 1
	}
	if isSequentialVolume(path) {
		return 1
	}
	if workers > 4 {
		return 4
	}
	return workers
}

// isSequentialVolume 判断 path 所在卷是否为 USB、可移动或带寻道惩罚的顺序介质。
func isSequentialVolume(path string) bool {
	vol := filepath.VolumeName(path)
	if vol == "" {
		return false
	}
	key := strings.ToUpper(vol)
	if v, ok := sequentialVolumeCache.Load(key); ok {
		return v.(bool)
	}
	seq := querySequentialVolume(vol)
	sequentialVolumeCache.Store(key, seq)
	return seq
}

func querySequentialVolume(vol string) bool {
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
	if out, _ := queryVolumeProperty(h, storageDeviceProperty); len(out) >= 32 &&
		binary.LittleEndian.Uint32(out[28:32]) == busTypeUsb {
		return true
	}
	// DEVICE_SEEK_PENALTY_DESCRIPTOR 的 IncursSeekPenalty 位于偏移 8。
	out, _ := queryVolumeProperty(h, storageDeviceSeekPenaltyProperty)
	return len(out) >= 9 && out[8] != 0
}

func queryVolumeProperty(h syscall.Handle, prop uint32) ([]byte, uint32) {
	var query [12]byte
	binary.LittleEndian.PutUint32(query[:4], prop)
	var out [1024]byte
	var ret uint32
	if err := syscall.DeviceIoControl(h, ioctlStorageQueryProperty,
		&query[0], uint32(len(query)), &out[0], uint32(len(out)), &ret, nil); err != nil {
		return nil, 0
	}
	if ret > uint32(len(out)) {
		ret = uint32(len(out))
	}
	return out[:ret], ret
}

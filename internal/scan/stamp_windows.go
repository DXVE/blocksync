//go:build windows

package scan

import (
	"context"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	fsctlReadFileUSNData = 0x000900EB
	fileReadAttributes   = 0x00000080
	// USN_RECORD_V2 固定部分为 60 字节，文件名紧随其后。
	usnRecordFixedSize = 60
	fileBasicInfoClass = 0
)

var procGetFileInformationByHandleEx = syscall.NewLazyDLL("kernel32.dll").NewProc("GetFileInformationByHandleEx")

var usnRecordPool = sync.Pool{
	New: func() any { return make([]uint64, 512) },
}

// fileBasicInfo 对应 FILE_BASIC_INFO，含 LastWriteTime 与 ChangeTime。
type fileBasicInfo struct {
	CreationTime   int64
	LastAccessTime int64
	LastWriteTime  int64
	ChangeTime     int64
	FileAttributes uint32
}

// changeTime 读取句柄的 ChangeTime（100 纳秒刻度）；失败时返回 0。
func changeTime(h syscall.Handle) int64 {
	var b fileBasicInfo
	r, _, _ := procGetFileInformationByHandleEx.Call(uintptr(h), fileBasicInfoClass,
		uintptr(unsafe.Pointer(&b)), unsafe.Sizeof(b))
	if r == 0 {
		return 0
	}
	return b.ChangeTime
}

// readFileUSNData FSCTL_READ_FILE_USN_DATA 的输入结构。
type readFileUSNData struct {
	MinMajorVersion uint16
	MaxMajorVersion uint16
}

// usnRecordHeader 输出缓冲里 USN_RECORD_V2 的前 60 字节固定部分。
type usnRecordHeader struct {
	RecordLength              uint32
	MajorVersion              uint16
	MinorVersion              uint16
	FileReferenceNumber       uint64
	ParentFileReferenceNumber uint64
	USN                       int64
	TimeStamp                 int64
	Reason                    uint32
	SourceInfo                uint32
	SecurityID                uint32
	FileAttributes            uint32
	FileNameLength            uint16
	FileNameOffset            uint16
}

// stampHandle 通过已打开的文件句柄查询变更凭据；非 NTFS 或未启用 USN 日志时返回无效凭据。
func stampHandle(h syscall.Handle) ChangeStamp {
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(h, &info); err != nil {
		return ChangeStamp{}
	}
	fileID := uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)

	// FSCTL_READ_FILE_USN_DATA 是 METHOD_NEITHER，输出缓冲需按 8 字节对齐。
	raw := usnRecordPool.Get().([]uint64)
	defer usnRecordPool.Put(raw)
	out := unsafe.Slice((*byte)(unsafe.Pointer(&raw[0])), len(raw)*8)
	in := readFileUSNData{MinMajorVersion: 2, MaxMajorVersion: 2}
	var ret uint32
	if err := syscall.DeviceIoControl(h, fsctlReadFileUSNData,
		(*byte)(unsafe.Pointer(&in)), 4, &out[0], uint32(len(out)), &ret, nil); err != nil {
		return ChangeStamp{}
	}
	if ret < usnRecordFixedSize {
		return ChangeStamp{}
	}
	rec := (*usnRecordHeader)(unsafe.Pointer(&out[0]))
	if rec.RecordLength < usnRecordFixedSize ||
		rec.FileReferenceNumber != fileID || rec.USN < 0 {
		return ChangeStamp{}
	}
	size := uint64(info.FileSizeHigh)<<32 | uint64(info.FileSizeLow)
	return ChangeStamp{
		Valid:        true,
		VolumeSerial: uint64(info.VolumeSerialNumber),
		FileID:       fileID,
		USN:          uint64(rec.USN),
		Size:         size,
		MtimeNano:    info.LastWriteTime.Nanoseconds(),
		CtimeNano:    changeTime(h),
	}
}

// ChangeStamp 查询当前句柄所指向文件的变更凭据。
func (f *File) ChangeStamp() ChangeStamp {
	return stampHandle(syscall.Handle(f.f.Fd()))
}

// QueryChangeStamp 按路径查询文件的变更凭据；无法取得凭据时返回无效值。
func QueryChangeStamp(ctx context.Context, path string) ChangeStamp {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ChangeStamp{}
	}
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return ChangeStamp{}
	}
	h, err := syscall.CreateFile(p, fileReadAttributes,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, 0, 0)
	if err != nil {
		return ChangeStamp{}
	}
	defer syscall.CloseHandle(h)
	return stampHandle(h)
}

// SetModTime 在已打开的句柄上还原修改时间。
func (f *File) SetModTime(t time.Time) error {
	ft := syscall.NsecToFiletime(t.UnixNano())
	return syscall.SetFileTime(syscall.Handle(f.f.Fd()), nil, nil, &ft)
}

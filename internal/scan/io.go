// 带超时与取消的文件句柄：每次阻塞 I/O 经可中断执行器，超时按设备无响应报错。
package scan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// ErrIOStalled 单次磁盘 I/O 超过时限仍未完成，通常意味着设备掉线或无响应。
var ErrIOStalled = errors.New("设备无响应或已断开")

// ioTimeout 单次磁盘 I/O 的最长等待时间，超过即中断。
var ioTimeout = 60 * time.Second

// File 是带超时与取消的文件句柄，方法语义与 os.File 对应。
type File struct {
	f    *os.File
	ctx  context.Context
	name string
}

var bufferPool sync.Pool

// GetBuffer 返回容量不小于 size 的缓冲，供大块读写复用；用完调用 PutBuffer 归还。
func GetBuffer(size int) []byte {
	if v := bufferPool.Get(); v != nil {
		if b, ok := v.([]byte); ok && cap(b) >= size {
			return b[:size]
		}
	}
	return make([]byte, size)
}

// PutBuffer 归还 GetBuffer 取得的缓冲；超过上限的大缓冲直接丢弃交由 GC 回收。
func PutBuffer(b []byte) {
	if cap(b) == 0 || cap(b) > 64<<20 {
		return
	}
	bufferPool.Put(b[:0])
}

// OpenFile 按 os.OpenFile 的方式打开文件，后续 I/O 受 ctx 与单次超时约束。
func OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (*File, error) {
	return openFile(ctx, name, flag, perm, false)
}

// OpenFileSequential 同 OpenFile，并提示系统按顺序访问（整文件扫描与复制使用）。
func OpenFileSequential(ctx context.Context, name string, flag int, perm os.FileMode) (*File, error) {
	return openFile(ctx, name, flag, perm, true)
}

// OpenFileWriteLocked 以读写方式打开文件，并阻止其他进程在句柄持有期间写入或删除；
// 用于在写入与校验期间证明目标内容未变。平台不支持排他打开时退化为普通打开。
func OpenFileWriteLocked(ctx context.Context, name string) (*File, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := openPlatformFileLocked(name, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	return &File{f: f, ctx: ctx, name: name}, nil
}

func openFile(ctx context.Context, name string, flag int, perm os.FileMode, sequential bool) (*File, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := openPlatformFile(name, flag, perm, sequential)
	if err != nil {
		return nil, err
	}
	return &File{f: f, ctx: ctx, name: name}, nil
}

// ReadAt 从偏移 off 读取 len(p) 字节；被取消或超时中断时返回 ctx 错误或 ErrIOStalled。
func (f *File) ReadAt(p []byte, off int64) (int, error) {
	var n int
	err := runIO(f.ctx, func() error {
		var e error
		n, e = f.f.ReadAt(p, off)
		return e
	})
	return n, err
}

// Read 按当前偏移读取，供 io.ReadFull 等按顺序读取的调用方使用。
func (f *File) Read(p []byte) (int, error) {
	var n int
	err := runIO(f.ctx, func() error {
		var e error
		n, e = f.f.Read(p)
		return e
	})
	return n, err
}

// WriteAt 向偏移 off 写入 len(p) 字节。
func (f *File) WriteAt(p []byte, off int64) (int, error) {
	var n int
	err := runIO(f.ctx, func() error {
		var e error
		n, e = f.f.WriteAt(p, off)
		return e
	})
	return n, err
}

// Stat 返回文件信息。
func (f *File) Stat() (os.FileInfo, error) {
	var fi os.FileInfo
	err := runIO(f.ctx, func() error {
		var e error
		fi, e = f.f.Stat()
		return e
	})
	return fi, err
}

// Truncate 改变文件长度。
func (f *File) Truncate(size int64) error {
	return runIO(f.ctx, func() error { return f.f.Truncate(size) })
}

// Sync 落盘刷新。
func (f *File) Sync() error {
	return runIO(f.ctx, func() error { return f.f.Sync() })
}

// Close 关闭句柄，不参与超时控制。
func (f *File) Close() error { return f.f.Close() }

func stalledError() error {
	return fmt.Errorf("%w：单次 I/O 超过 %s 未完成", ErrIOStalled, ioTimeout)
}

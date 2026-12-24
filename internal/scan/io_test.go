//go:build windows

package scan

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 已取消的上下文在打开或扫描前即返回 context.Canceled。
func TestScanContextCanceled(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f.bin")
	writeFile(t, p, rndBytes(128*1024, 7))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ScanFull(ctx, p, testLB, testSB, 2); !errors.Is(err, context.Canceled) {
		t.Fatalf("ScanFull 应返回 context.Canceled，得到 %v", err)
	}
	if _, err := ScanDiff(ctx, p, testLB, testSB, nil, 2); !errors.Is(err, context.Canceled) {
		t.Fatalf("ScanDiff 应返回 context.Canceled，得到 %v", err)
	}
	if _, err := CopyFull(ctx, p, filepath.Join(dir, "out.bin"), testLB, testSB, 2); !errors.Is(err, context.Canceled) {
		t.Fatalf("CopyFull 应返回 context.Canceled，得到 %v", err)
	}
}

// 阻塞读在 ctx 取消时由 CancelSynchronousIo 中断，返回 context.Canceled。
func TestFileReadCanceledByContext(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	f := &File{f: r, ctx: ctx}
	if _, err := f.Read(make([]byte, 8)); !errors.Is(err, context.Canceled) {
		t.Fatalf("阻塞读应因取消返回 context.Canceled，得到 %v", err)
	}
}

// 阻塞读超过单次时限时由看门狗中断，返回 ErrIOStalled。
func TestFileReadTimeout(t *testing.T) {
	old := ioTimeout
	ioTimeout = 150 * time.Millisecond
	defer func() { ioTimeout = old }()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	f := &File{f: r, ctx: context.Background()}
	if _, err := f.Read(make([]byte, 8)); !errors.Is(err, ErrIOStalled) {
		t.Fatalf("阻塞读应因超时返回 ErrIOStalled，得到 %v", err)
	}
}

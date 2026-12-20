//go:build windows

package scan

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 读取与扫描不得推进变更凭据，否则快速跳过会在下一轮失效。
func TestChangeStampStableAcrossRead(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.bin")
	if err := os.WriteFile(p, []byte("0123456789abcdef"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := QueryChangeStamp(context.Background(), p)
	if !before.Valid {
		t.Skip("当前文件系统不提供变更凭据")
	}
	if _, err := os.ReadFile(p); err != nil {
		t.Fatal(err)
	}
	if _, err := ScanFull(context.Background(), p, testLB, testSB, 1); err != nil {
		t.Fatal(err)
	}
	after := QueryChangeStamp(context.Background(), p)
	if !after.Valid || !before.Equal(after) {
		t.Fatalf("读取后凭据不应变化：before=%+v after=%+v", before, after)
	}
}

// 等长且还原 mtime 的改写仍须推进 USN，使旧证明失效。
func TestChangeStampDetectsSameSizeSameMtimeRewrite(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.bin")
	orig := []byte("0123456789abcdef")
	if err := os.WriteFile(p, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	before := QueryChangeStamp(context.Background(), p)
	if !before.Valid {
		t.Skip("当前文件系统不提供变更凭据")
	}
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("FEDCBA9876543210"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	after := QueryChangeStamp(context.Background(), p)
	if !after.Valid {
		t.Fatal("改写后应仍能取得凭据")
	}
	if before.Equal(after) {
		t.Fatalf("等长且还原 mtime 的改写必须改变凭据：%+v", after)
	}
}

// 文件被替换为另一个文件对象时，即使内容与时间一致，文件标识也不同。
func TestChangeStampDetectsReplacement(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.bin")
	now := time.Now()
	if err := os.WriteFile(p, []byte("same"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, now, now); err != nil {
		t.Fatal(err)
	}
	before := QueryChangeStamp(context.Background(), p)
	if !before.Valid {
		t.Skip("当前文件系统不提供变更凭据")
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("same"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, now, now); err != nil {
		t.Fatal(err)
	}
	after := QueryChangeStamp(context.Background(), p)
	if !after.Valid || before.Equal(after) {
		t.Fatalf("替换文件对象后凭据必须变化：before=%+v after=%+v", before, after)
	}
}

//go:build windows

package mirror

import (
	"os"
	"path/filepath"
	"testing"

	"blocksync/internal/state"
)

// 占用期间目标文件不可写、不可删，释放后恢复。
func TestHoldBlocksWriteAndDelete(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	held, skipped, err := Hold(dir)
	if err != nil || held != 1 || skipped != 0 {
		Release()
		t.Fatalf("持有结果不符：held=%d skipped=%d err=%v", held, skipped, err)
	}
	if _, err := os.OpenFile(p, os.O_WRONLY, 0); err == nil {
		Release()
		t.Fatal("占用期间写入本应被拒绝")
	}
	if err := os.Remove(p); err == nil {
		Release()
		t.Fatal("占用期间删除本应被拒绝")
	}
	Release()
	f, err := os.OpenFile(p, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("释放后仍无法写入: %v", err)
	}
	f.Close()
	if err := os.Remove(p); err != nil {
		t.Fatalf("释放后仍无法删除: %v", err)
	}
}

// .blocksync 状态目录不参与占用，索引与锁照常可写。
func TestHoldSkipsStateDir(t *testing.T) {
	dir := t.TempDir()
	idx := filepath.Join(state.Dir(dir), "idx")
	if err := os.MkdirAll(filepath.Dir(idx), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(idx, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	held, _, err := Hold(dir)
	defer Release()
	if err != nil || held != 1 {
		t.Fatalf("只应占用数据文件：held=%d err=%v", held, err)
	}
	f, err := os.OpenFile(idx, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf(".blocksync 不应被占用: %v", err)
	}
	f.Close()
}

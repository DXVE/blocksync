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

// 自身以排他写句柄写完并关闭后，凭据除 USN 因关闭记录推进外其余不变，
// SealedAfterClose 应接受；关闭后又被外部改写改变了 ChangeTime 或 mtime 则拒绝。
func TestSealedAfterCloseAcceptsOwnCloseRecord(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.bin", "长文件名测试中文名.bin"} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}
		f, err := OpenFileWriteLocked(context.Background(), p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte("world"), 0); err != nil {
			t.Fatal(err)
		}
		if err := f.Sync(); err != nil {
			t.Fatal(err)
		}
		fixed := time.Date(2020, 1, 2, 3, 4, 5, 0, time.Local)
		if err := f.SetModTime(fixed); err != nil {
			t.Fatal(err)
		}
		before := f.ChangeStamp()
		if !before.Valid {
			f.Close()
			t.Skip("当前文件系统不提供变更凭据")
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		after := QueryChangeStamp(context.Background(), p)
		if !SealedAfterClose(before, after) {
			t.Fatalf("自身关闭后的凭据应通过校验：before=%+v after=%+v", before, after)
		}
		// 关闭后被外部改写：修改时间变了必须拒绝。
		if err := os.WriteFile(p, []byte("HELLO"), 0o644); err != nil {
			t.Fatal(err)
		}
		external := QueryChangeStamp(context.Background(), p)
		if SealedAfterClose(before, external) {
			t.Fatalf("关闭后被外部改写应拒绝：before=%+v external=%+v", before, external)
		}
		// 等过系统时钟刻度后再做等长且还原 mtime 的改写，ChangeTime 必须拒绝。
		time.Sleep(20 * time.Millisecond)
		if err := os.WriteFile(p, []byte("WORLD"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, fixed, fixed); err != nil {
			t.Fatal(err)
		}
		rewritten := QueryChangeStamp(context.Background(), p)
		if SealedAfterClose(before, rewritten) {
			t.Fatalf("关闭后被外部等长改写并还原 mtime 应拒绝：before=%+v rewritten=%+v", before, rewritten)
		}
	}
}

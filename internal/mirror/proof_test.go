package mirror

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"blocksync/internal/scan"
)

// 目标被等长且还原 mtime 改写时，旧证明失效，只重扫目标并修复，不重读源。
func TestTargetSameSizeSameMtimeRewriteInvalidatesProof(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	data := rnd(220*1024, 801)
	write(t, filepath.Join(src, "a.bin"), data)
	run(t, src, dst, false)
	p := filepath.Join(dst, "a.bin")
	if !scan.QueryChangeStamp(context.Background(), p).Valid {
		t.Skip("当前文件系统不提供变更凭据")
	}

	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	bad := append([]byte(nil), data...)
	copy(bad[50000:51000], rnd(1000, 802))
	if err := os.WriteFile(p, bad, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}

	rep := run(t, src, dst, false)
	if rep.FilesChanged != 1 || rep.BytesRead >= 2*uint64(len(data)) {
		t.Fatalf("应只重扫目标并修复：改动 %d，读取 %d", rep.FilesChanged, rep.BytesRead)
	}
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("目标应被修复为源内容")
	}
}

// 目标被替换为同内容的新文件对象时，文件标识变化使证明失效，重新读取校验后仍无写入。
func TestTargetReplacedObjectRebuildsProof(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	data := rnd(64*1024, 811)
	write(t, filepath.Join(src, "a.bin"), data)
	run(t, src, dst, false)
	p := filepath.Join(dst, "a.bin")
	if !scan.QueryChangeStamp(context.Background(), p).Valid {
		t.Skip("当前文件系统不提供变更凭据")
	}
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	write(t, p, data)
	if err := os.Chtimes(p, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	rep := run(t, src, dst, false)
	if rep.BytesWritten != 0 {
		t.Fatalf("内容一致时不应写入，实际 %d", rep.BytesWritten)
	}
	if scan.QueryChangeStamp(context.Background(), p).Valid {
		next := run(t, src, dst, false)
		if next.BytesRead != 0 {
			t.Fatalf("证明重建后下一轮应跳过读取，实际 %d", next.BytesRead)
		}
	}
}

// 已验证状态损坏时不能复用旧索引，必须退回两侧全量读取并重建证明。
func TestCorruptVerifiedStateFallsBackToFullScan(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	data := rnd(160*1024, 821)
	write(t, filepath.Join(src, "a.bin"), data)
	run(t, src, dst, false)
	p := filepath.Join(dst, "a.bin")
	if !scan.QueryChangeStamp(context.Background(), p).Valid {
		t.Skip("当前文件系统不提供变更凭据")
	}
	ver := filepath.Join(dst, ".blocksync", "verified", "a.bin.ver")
	if err := os.WriteFile(ver, []byte("broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep := run(t, src, dst, false)
	if rep.BytesWritten != 0 {
		t.Fatalf("内容一致时不应写入，实际 %d", rep.BytesWritten)
	}
	if rep.BytesRead != 2*uint64(len(data)) {
		t.Fatalf("状态损坏应退回两侧全量读取，实际 %d", rep.BytesRead)
	}
	next := run(t, src, dst, false)
	if next.BytesRead != 0 {
		t.Fatalf("重建证明后下一轮应跳过读取，实际 %d", next.BytesRead)
	}
}

// 排他写句柄持有期间阻止其他写打开，释放后恢复，证明写入窗口内目标不会被外部改写。
func TestWriteLockedHandleBlocksConcurrentWriter(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("排他共享模式仅 Windows 生效")
	}
	p := filepath.Join(t.TempDir(), "a.bin")
	write(t, p, []byte("12345678"))
	f, err := scan.OpenFileWriteLocked(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.OpenFile(p, os.O_RDWR, 0); err == nil {
		f.Close()
		t.Fatal("持有排他写句柄时其他写打开应被拒绝")
	}
	if _, err := f.WriteAt([]byte("abcd"), 0); err != nil {
		f.Close()
		t.Fatalf("锁内写入应成功: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	g, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("释放后应可重新写入: %v", err)
	}
	g.Close()
}

// 排他写句柄打开前若目标已被改动，凭据复核必须拒绝继续写入。
func TestLockedWriteDetectsTargetChangeAfterProof(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	data := rnd(32*1024, 831)
	write(t, filepath.Join(src, "a.bin"), data)
	write(t, filepath.Join(dst, "a.bin"), data)
	p := filepath.Join(dst, "a.bin")
	before := scan.QueryChangeStamp(context.Background(), p)
	if !before.Valid {
		t.Skip("当前文件系统不提供变更凭据")
	}
	// 证明取得后目标被外部改写
	mod := append([]byte(nil), data...)
	mod[100] ^= 0xFF
	if err := os.WriteFile(p, mod, 0o644); err != nil {
		t.Fatal(err)
	}
	after := scan.QueryChangeStamp(context.Background(), p)
	if before.Equal(after) {
		t.Fatal("改写后凭据必须变化")
	}
	f, err := scan.OpenFileWriteLocked(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	cur := f.ChangeStamp()
	f.Close()
	if !cur.Valid || cur.Equal(before) {
		t.Fatalf("句柄读到的凭据应反映改动: %+v", cur)
	}
}

// 仅目标变化时，源侧凭据仍成立，只读目标；修复后证明与索引均更新。
func TestOnlyTargetChangedStillReusesSourceIndex(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	data := rnd(200*1024, 841)
	write(t, filepath.Join(src, "a.bin"), data)
	run(t, src, dst, false)
	p := filepath.Join(dst, "a.bin")
	if !scan.QueryChangeStamp(context.Background(), p).Valid {
		t.Skip("当前文件系统不提供变更凭据")
	}
	// 目标尾部追加，触发截断或写入路径
	grown := append(append([]byte(nil), data...), make([]byte, 4096)...)
	if err := os.WriteFile(p, grown, 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(p, future, future); err != nil {
		t.Fatal(err)
	}
	rep := run(t, src, dst, false)
	if rep.FilesChanged != 1 {
		t.Fatalf("应修复目标，实际改动 %d", rep.FilesChanged)
	}
	// 目标扫描 + 区间写入读取 + 区间校验，不应包含整份源扫描
	if rep.BytesRead >= uint64(len(data))+uint64(len(grown)) {
		t.Fatalf("源侧未变时不应整份重读源，实际读取 %d", rep.BytesRead)
	}
	got, err := os.ReadFile(p)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("目标应被修复: err=%v", err)
	}
}

// 增量写入后保存的证明必须对下一轮直接成立，下一轮不再整份重读目标。
func TestIncrementalWriteKeepsProofForNextRun(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	data := rnd(200*1024, 851)
	p := filepath.Join(src, "a.bin")
	write(t, p, data)
	run(t, src, dst, false)
	if !scan.QueryChangeStamp(context.Background(), filepath.Join(dst, "a.bin")).Valid {
		t.Skip("当前文件系统不提供变更凭据")
	}
	mod := append([]byte(nil), data...)
	copy(mod[1000:1100], []byte("changed"))
	write(t, p, mod)
	if rep := run(t, src, dst, false); rep.FilesChanged != 1 || rep.BytesWritten == 0 {
		t.Fatalf("应写入变化块，实际改动 %d、写入 %d", rep.FilesChanged, rep.BytesWritten)
	}
	next := run(t, src, dst, false)
	if next.FilesChanged != 0 || next.BytesRead != 0 {
		t.Fatalf("上一轮保存的证明应直接成立，下一轮不应读取：改动 %d，读取 %d", next.FilesChanged, next.BytesRead)
	}
}

// 仅源修改时间变化时，增量扫描不写目标；关闭探测句柄后的新凭据仍须可用于下一轮跳过。
func TestMetadataOnlyChangeKeepsProofAfterScan(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	data := rnd(200*1024, 861)
	p := filepath.Join(src, "a.bin")
	write(t, p, data)
	run(t, src, dst, false)
	if !scan.QueryChangeStamp(context.Background(), filepath.Join(dst, "a.bin")).Valid {
		t.Skip("当前文件系统不提供变更凭据")
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(p, future, future); err != nil {
		t.Fatal(err)
	}
	rep := run(t, src, dst, false)
	if rep.FilesChanged != 0 || rep.BytesWritten != 0 || rep.BytesRead != uint64(len(data)) {
		t.Fatalf("仅元数据变化应只扫描源且不写目标：改动 %d、写入 %d、读取 %d", rep.FilesChanged, rep.BytesWritten, rep.BytesRead)
	}
	next := run(t, src, dst, false)
	if next.FilesChanged != 0 || next.BytesRead != 0 {
		t.Fatalf("关闭目标句柄后的证明应使下一轮直接跳过：改动 %d、读取 %d", next.FilesChanged, next.BytesRead)
	}
}

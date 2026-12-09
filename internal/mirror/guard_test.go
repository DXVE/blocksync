package mirror

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"blocksync/internal/index"
	"blocksync/internal/scan"
	"blocksync/internal/state"
)

func countFiles(t *testing.T, root string) int {
	t.Helper()
	var n int
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		if rel == ".blocksync" || strings.HasPrefix(rel, ".blocksync"+string(filepath.Separator)) {
			return nil
		}
		n++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCheckRootsRejectsOverlap(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	sub := filepath.Join(src, "inner")
	for _, d := range []string{src, dst, sub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		name    string
		src     string
		dst     string
		wantErr string
	}{
		{"相同目录", src, src, "相同"},
		{"输出是输入的上级", src, root, "包含输入目录"},
		{"输出是输入的下级", src, sub, "位于输入目录之内"},
	}
	for _, c := range cases {
		err := CheckRoots(c.src, c.dst)
		if err == nil {
			t.Fatalf("%s: 应拒绝", c.name)
		}
		if !strings.Contains(err.Error(), c.wantErr) {
			t.Fatalf("%s: 错误信息应包含 %q，实际 %v", c.name, c.wantErr, err)
		}
	}
	if err := CheckRoots(src, dst); err != nil {
		t.Fatalf("互不包含的目录应通过: %v", err)
	}
}

// 输出目录是输入目录的上级时，镜像删除会把源文件当多余文件；必须在动手前拒绝。
func TestRunRefusesNestedTarget(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	write(t, filepath.Join(src, "a.bin"), rnd(1000, 1))
	write(t, filepath.Join(root, "other.bin"), rnd(100, 2))

	_, err := Run(Options{
		Source: src, Target: root, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes, AllowMassDelete: true,
	})
	if err == nil {
		t.Fatal("套在输入目录外的输出目录必须被拒绝")
	}
	if _, err := os.Stat(filepath.Join(src, "a.bin")); err != nil {
		t.Fatalf("源文件不应受影响: %v", err)
	}
}

// 相对路径（如 sync .\src .\dst）同样通过校验，不能被误判为越界。
func TestRunAcceptsRelativePaths(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"src", "dst"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(root, "src", "a.bin"), rnd(4096, 8))

	t.Chdir(root)
	rep, err := Run(Options{Source: "src", Target: "dst", LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes})
	if err != nil {
		t.Fatalf("相对路径不应被拒绝: %v", err)
	}
	if rep.FilesChanged != 1 {
		t.Fatalf("应写入 1 个文件，实际 %d", rep.FilesChanged)
	}
	if _, err := os.Stat(filepath.Join(root, "dst", "a.bin")); err != nil {
		t.Fatalf("目标文件未写入: %v", err)
	}
}

func TestMassDeleteRequiresOptIn(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(src, "keep.bin"), rnd(100, 3))
	for i := 0; i < 120; i++ {
		write(t, filepath.Join(dst, fmt.Sprintf("old-%03d.bin", i)), []byte("x"))
	}

	o := Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}
	if _, err := Run(o); err == nil || !strings.Contains(err.Error(), "安全上限") {
		t.Fatalf("应触发批量删除保护，实际 %v", err)
	}
	if n := countFiles(t, dst); n != 120 {
		t.Fatalf("被拒绝时目标目录不应改变，实际 %d 个文件", n)
	}

	o.AllowMassDelete = true
	if _, err := Run(o); err != nil {
		t.Fatal(err)
	}
	if n := countFiles(t, dst); n != 1 {
		t.Fatalf("放行后应只剩源端文件，实际 %d 个", n)
	}
}

func TestConfirmCancelWritesNothing(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(src, "a.bin"), rnd(500, 4))
	write(t, filepath.Join(dst, "old.bin"), rnd(20, 5))

	asked := 0
	_, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes,
		Confirm: func(p Plan) (bool, error) {
			asked++
			if !p.NeedsConfirm() {
				t.Error("只在需要确认时才应询问")
			}
			if p.DeleteFiles != 1 || p.NewFiles != 1 {
				t.Errorf("计划统计不符: %+v", p)
			}
			return false, nil
		},
	})
	if !errors.Is(err, ErrCancelled) {
		t.Fatalf("应返回取消，实际 %v", err)
	}
	if asked != 1 {
		t.Fatalf("应询问一次，实际 %d", asked)
	}
	if _, err := os.Stat(filepath.Join(dst, "a.bin")); !os.IsNotExist(err) {
		t.Fatal("取消后不应写入任何文件")
	}
	if _, err := os.Stat(filepath.Join(dst, "old.bin")); err != nil {
		t.Fatal("取消后不应删除任何文件")
	}
}

// 日常运行（无删除、非首次）不应打扰用户。
func TestConfirmSkippedWhenRoutine(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(src, "a.bin"), rnd(4096, 6))
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}); err != nil {
		t.Fatal(err)
	}

	write(t, filepath.Join(src, "a.bin"), rnd(4096, 7))
	asked := 0
	if _, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes,
		Confirm: func(Plan) (bool, error) {
			asked++
			return true, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if asked != 0 {
		t.Fatalf("常规增量运行不应询问，实际询问 %d 次", asked)
	}
}

// 镜像语义只看方向:目标端更新、更长或索引缺失都不改变处理方式,
// 一律以输入为准写出,不产生确认。
func TestMirrorIgnoresTargetState(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	want := rnd(16<<10, 81)
	write(t, filepath.Join(src, "a.bin"), want)
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}); err != nil {
		t.Fatal(err)
	}

	// 目标端更长、内容更新:写入后应截到源长度
	write(t, filepath.Join(dst, "a.bin"), rnd(64<<10, 82))

	asked := 0
	if _, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes,
		Confirm:  func(Plan) (bool, error) { asked++; return true, nil },
	}); err != nil {
		t.Fatal(err)
	}
	if asked != 0 {
		t.Fatalf("镜像不应因目标状态询问，实际询问 %d 次", asked)
	}
	got, err := os.ReadFile(filepath.Join(dst, "a.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("目标应被写成输入内容，实际长度 %d", len(got))
	}
}

// 目标的逐文件索引缺失或损坏不影响镜像结果,也不触发确认。
func TestMirrorIgnoresTargetIndexState(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	want := rnd(16<<10, 91)
	write(t, filepath.Join(src, "a.bin"), want)
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}); err != nil {
		t.Fatal(err)
	}
	// 目标索引换成损坏内容,目标数据也被改过且更旧
	if err := os.WriteFile(filepath.Join(dst, ".blocksync", "idx", "a.bin.idx"), []byte("broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dst, "a.bin"), rnd(16<<10, 92))

	asked := 0
	if _, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes,
		Confirm:  func(Plan) (bool, error) { asked++; return true, nil },
	}); err != nil {
		t.Fatal(err)
	}
	if asked != 0 {
		t.Fatalf("镜像不应因索引状态询问，实际询问 %d 次", asked)
	}
	got, err := os.ReadFile(filepath.Join(dst, "a.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("目标应被写成输入内容")
	}
}

// 输入目录没有任何数据文件时，镜像会删光输出侧，必须让人确认。
func TestEmptySourceRequiresConfirm(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// 目标侧已有索引目录，FirstRun 不成立，空输入才是本轮唯一的异常信号
	if err := os.MkdirAll(index.NewStore(state.Dir(dst)).Root(), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dst, "a.bin"), rnd(64, 1))
	write(t, filepath.Join(dst, "b.bin"), rnd(64, 2))

	var got Plan
	_, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes, AllowMassDelete: true,
		Confirm: func(p Plan) (bool, error) { got = p; return false, nil },
	})
	if !errors.Is(err, ErrCancelled) {
		t.Fatalf("空输入应要求确认，实际 %v", err)
	}
	if !got.SrcEmpty || !got.NeedsConfirm() {
		t.Fatalf("应标记输入为空，实际 %+v", got)
	}
	if !strings.Contains(got.Summary(), "输入目录没有任何数据文件") {
		t.Fatalf("摘要应说明会清空输出：%v", got.Summary())
	}
	if n := countFiles(t, dst); n != 2 {
		t.Fatalf("取消后目标不应改变，实际剩 %d 个文件", n)
	}

	// 确认后按镜像语义清空
	if _, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes, AllowMassDelete: true,
		Confirm: func(Plan) (bool, error) { return true, nil },
	}); err != nil {
		t.Fatal(err)
	}
	if n := countFiles(t, dst); n != 0 {
		t.Fatalf("确认后应清空目标，实际剩 %d 个文件", n)
	}
}

// 输入侧被跳过的条目（联接点、符号链接）不能牵连输出侧同名子树：
// 那些内容在源侧没有可比对象，删掉不可恢复。
func TestSkippedSourceProtectsTargetTree(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	outside := filepath.Join(root, "outside")
	for _, d := range []string{src, dst, outside, filepath.Join(dst, "link")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(outside, "x.bin"), []byte("outside"))
	write(t, filepath.Join(dst, "link", "important.bin"), []byte("TARGET-ONLY"))
	write(t, filepath.Join(dst, "stale.bin"), []byte("stale"))
	write(t, filepath.Join(src, "keep.bin"), []byte("k"))

	if err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(src, "link"), outside).Run(); err != nil {
		t.Skip("无法创建联接，跳过:", err)
	}

	rep, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes, AllowMassDelete: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, "link", "important.bin")); err != nil {
		t.Fatalf("被跳过条目的同名子树不应被删除: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "stale.bin")); !os.IsNotExist(err) {
		t.Fatal("源侧确实不存在的普通文件仍应被删除")
	}
	if rep.FilesDeleted != 1 {
		t.Fatalf("只应删除 stale.bin，实际删除 %d 个", rep.FilesDeleted)
	}
}

// 目标文件在扫描之后被外部改短时，区间写入不能继续：否则会写出新旧混杂的内容。
func TestTargetChangedAfterScanAborts(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	base := rnd(256*1024, 501)
	write(t, filepath.Join(src, "a.bin"), base)
	// 先建镜像与索引，排除首次同步
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}); err != nil {
		t.Fatal(err)
	}
	mod := append([]byte(nil), base...)
	copy(mod[3000:3100], []byte("SRC-CHANGE"))
	write(t, filepath.Join(src, "a.bin"), mod)

	dstFile := filepath.Join(dst, "a.bin")
	// 多一个待删除文件，使本轮进入确认阶段；在回调里改短目标，
	// 此时两侧扫描与区间计算都已完成，写入前的复核才会发现差异。
	write(t, filepath.Join(dst, "stale.bin"), []byte("stale"))
	_, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes, AllowMassDelete: true,
		Confirm: func(Plan) (bool, error) {
			return true, os.Truncate(dstFile, 1024)
		},
	})
	if err == nil || !strings.Contains(err.Error(), "扫描后被改动") {
		t.Fatalf("目标在扫描后被改动时必须中止，实际 %v", err)
	}
	if st, statErr := os.Stat(dstFile); statErr != nil || st.Size() != 1024 {
		t.Fatalf("中止后不应改写目标，实际 %v size=%d", statErr, st.Size())
	}
}

// 源文件被保时间戳地原地改写时，本轮哈希仍来自本次读取，
// 写下去的内容与写入后校验都以真实内容为准，不依赖任何历史索引。
func TestStaleMetadataStillCopiesRealContent(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	base := rnd(256*1024, 601)
	write(t, filepath.Join(src, "a.bin"), base)
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}); err != nil {
		t.Fatal(err)
	}

	// 源文件原地改写但保留大小与修改时间
	srcFile := filepath.Join(src, "a.bin")
	st, err := os.Stat(srcFile)
	if err != nil {
		t.Fatal(err)
	}
	tampered := append([]byte(nil), base...)
	copy(tampered[10000:10100], []byte("SOURCE-REAL-NEW"))
	write(t, srcFile, tampered)
	if err := os.Chtimes(srcFile, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	// 目标侧另造一处差异，迫使本轮进入写入
	dstFile := filepath.Join(dst, "a.bin")
	stray := append([]byte(nil), base...)
	copy(stray[200000:200100], []byte("TARGET-STRAY"))
	write(t, dstFile, stray)

	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}); err != nil {
		t.Fatalf("常规同步不应报错: %v", err)
	}
	got, err := os.ReadFile(dstFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, tampered) {
		t.Fatal("目标应等于源文件的真实内容")
	}
}

// 源文件在运行期间被改写时，不能继续按旧区间写入。
func TestSourceChangedMidRunAborts(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	outside := filepath.Join(root, "outside")
	for _, d := range []string{src, dst, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	base := rnd(256*1024, 611)
	write(t, filepath.Join(src, "a.bin"), base)
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}); err != nil {
		t.Fatal(err)
	}
	mod := append([]byte(nil), base...)
	copy(mod[3000:3100], []byte("SRC-CHANGE"))
	write(t, filepath.Join(src, "a.bin"), mod)
	write(t, filepath.Join(dst, "stale.bin"), []byte("x"))

	srcFile := filepath.Join(src, "a.bin")
	_, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes, AllowMassDelete: true,
		Confirm: func(Plan) (bool, error) {
			// 扫描完成后源文件又被写一次
			later := append([]byte(nil), mod...)
			copy(later[100000:100100], []byte("LATE-WRITE"))
			return true, os.WriteFile(srcFile, later, 0o644)
		},
	})
	if err == nil || !strings.Contains(err.Error(), "源文件在运行期间被改动") {
		t.Fatalf("源文件运行期间被改动时应中止，实际 %v", err)
	}
}

// 删除默认进入输出侧回收站，文件不丢失，且可从回收站找回。
func TestDeleteMovesToTrash(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(src, "keep.bin"), rnd(100, 1))
	write(t, filepath.Join(dst, "drop.bin"), []byte("RECOVERABLE"))
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes, AllowMassDelete: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, "drop.bin")); !os.IsNotExist(err) {
		t.Fatal("输出侧仍应看不到被删文件")
	}
	// 回收站在 .blocksync/trash/<时间戳>/drop.bin
	var found string
	err := filepath.Walk(filepath.Join(dst, ".blocksync", "trash"), func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		found = p
		return nil
	})
	if err != nil || found == "" {
		t.Fatalf("回收站里应能找到被删文件，err=%v found=%q", err, found)
	}
	b, err := os.ReadFile(found)
	if err != nil || string(b) != "RECOVERABLE" {
		t.Fatalf("回收站里的内容应完整: err=%v %q", err, b)
	}

	// 再删一个，同样进回收站
	write(t, filepath.Join(dst, "drop2.bin"), []byte("gone2"))
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes, AllowMassDelete: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, "drop2.bin")); !os.IsNotExist(err) {
		t.Fatal("第二个文件也应被移走")
	}
}

// 回收站不应进入同步范围，也不应因它而反复出现在删除清单里。
func TestTrashIsExcluded(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(src, "keep.bin"), rnd(100, 1))
	write(t, filepath.Join(dst, "drop.bin"), []byte("x"))
	for i := 0; i < 2; i++ {
		if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes, AllowMassDelete: true}); err != nil {
			t.Fatal(err)
		}
	}
	files, err := scan.Walk(dst, scan.DefaultExcludes)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasPrefix(f.Rel, ".blocksync/") || f.Rel == ".blocksync" {
			t.Fatalf("回收站不应出现在同步扫描里: %s", f.Rel)
		}
	}
}

package mirror

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// 目标端比源端更长时必须进入确认摘要：写入后末尾被截断，这部分目标数据会丢失。
func TestConfirmWhenTargetWillBeTruncated(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(src, "v.vmdk"), rnd(8<<10, 11))
	write(t, filepath.Join(dst, "v.vmdk"), rnd(20<<10, 12))
	// 首次同步先建索引，避免 FirstRun 掩盖截短这一条件
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}); err != nil {
		t.Fatal(err)
	}
	// 目标被外部追加写大，源不变：此时方向若反了就会丢目标多出的部分
	write(t, filepath.Join(dst, "v.vmdk"), rnd(24<<10, 13))

	var got Plan
	_, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes,
		Confirm: func(p Plan) (bool, error) {
			got = p
			return false, nil
		},
	})
	if !errors.Is(err, ErrCancelled) {
		t.Fatalf("目标更长时应要求确认，实际 %v", err)
	}
	if got.TruncateFiles != 1 || got.TruncateBytes != int64(24<<10)-int64(8<<10) {
		t.Fatalf("截短统计不符：files=%d bytes=%d", got.TruncateFiles, got.TruncateBytes)
	}
	if s := got.Summary(); !strings.Contains(s, "预计变更 1 个文件：v.vmdk") {
		t.Fatalf("摘要应把截短计入变更并列出文件名：\n%s", s)
	}
	if d := got.Details(); !strings.Contains(d, "末尾共") || !strings.Contains(d, "目标更长=1") {
		t.Fatalf("明细应写明截短与丢失体积：\n%s", d)
	}
}

// 目标自上次同步后未改动时（时间戳取整误差那一档）不应误报：
// 判定看目标与它自己索引是否一致，而不是看它比源更晚。
func TestUntouchedTargetNotReported(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	data := rnd(16<<10, 21)
	write(t, filepath.Join(src, "a.bin"), data)
	// 先建索引，排除「首次同步」这项独立的确认条件
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}); err != nil {
		t.Fatal(err)
	}
	// 只改源端，目标原样未动：不构成覆盖目标外部改动，不应询问
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(src, "a.bin"), future, future); err != nil {
		t.Fatal(err)
	}
	asked := 0
	if _, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes,
		Confirm:  func(Plan) (bool, error) { asked++; return true, nil },
	}); err != nil {
		t.Fatal(err)
	}
	if asked != 0 {
		t.Fatalf("目标未被外部改动时不应询问，实际 %d 次", asked)
	}
}

// 目标被改成等长新内容、mtime 回拨成与源一致时，元数据与目标索引完全吻合，
// 无法在计划阶段判定「被外部改过」。这里锁定该边界的行为：不误报询问，
// 也不产生混杂内容——只有在源端也有改动时才会写入，且写后校验能兜住混杂。
func TestEqualSizeEqualMtimeIsIndistinguishable(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(src, "a.bin"), rnd(16<<10, 31))
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}); err != nil {
		t.Fatal(err)
	}
	// 目标改成新内容，再把 mtime 精确还原成索引里记录的值
	dstSt, err := os.Stat(filepath.Join(dst, "a.bin"))
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dst, "a.bin"), rnd(16<<10, 32))
	if err := os.Chtimes(filepath.Join(dst, "a.bin"), dstSt.ModTime(), dstSt.ModTime()); err != nil {
		t.Fatal(err)
	}
	asked := 0
	// 源端未变：本轮无写入动作，不会丢数据，也就不应打扰
	if _, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes,
		Confirm:  func(Plan) (bool, error) { asked++; return true, nil },
	}); err != nil {
		t.Fatal(err)
	}
	if asked != 0 {
		t.Fatalf("元数据无法区分的场景不应询问，实际 %d 次", asked)
	}
}

// 目标被外部改动且 mtime 比源更旧（保留时间戳的复制工具造成的状态）时同样必须确认。
func TestOverwriteDetectedWithOlderMtime(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(src, "a.bin"), rnd(16<<10, 41))
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dst, "a.bin"), rnd(16<<10, 42))
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(dst, "a.bin"), old, old); err != nil {
		t.Fatal(err)
	}
	var got Plan
	_, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes,
		Confirm:  func(p Plan) (bool, error) { got = p; return false, nil },
	})
	if !errors.Is(err, ErrCancelled) {
		t.Fatalf("mtime 更旧但目标被改过时应要求确认，实际 %v", err)
	}
	if got.OverwriteFiles != 1 {
		t.Fatalf("应统计 1 个将被覆盖的文件，实际 %d", got.OverwriteFiles)
	}
}

// 目标被外部追加写大（mtime 可能更旧）时，截短与覆盖两条都要报出来。
func TestGrownTargetReportsBoth(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(src, "a.bin"), rnd(16<<10, 51))
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dst, "a.bin"), rnd(64<<10, 52))
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(dst, "a.bin"), old, old); err != nil {
		t.Fatal(err)
	}
	var got Plan
	_, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes,
		Confirm:  func(p Plan) (bool, error) { got = p; return false, nil },
	})
	if !errors.Is(err, ErrCancelled) {
		t.Fatalf("目标被改大时应要求确认，实际 %v", err)
	}
	if got.TruncateFiles != 1 || got.OverwriteFiles != 1 {
		t.Fatalf("应同时统计截短与覆盖：truncate=%d overwrite=%d", got.TruncateFiles, got.OverwriteFiles)
	}
}

// 删除目标该文件的索引后，覆盖判定退回「目标比源端更新」的时间容差比较；
// 容差内的差异不询问，避免旧索引意外丢失后日常同步被打扰。
func TestFallbackToleranceIgnoresWithinSlack(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(src, "a.bin"), rnd(16<<10, 61))
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}); err != nil {
		t.Fatal(err)
	}
	// 只删该文件的索引，保留 .blocksync 目录，FirstRun 不成立，退回路径才会生效
	// 「.idx」对应 index 包未导出的 indexExt
	if err := os.Remove(filepath.Join(index.NewStore(state.Dir(dst)).Root(), "a.bin"+".idx")); err != nil {
		t.Fatal(err)
	}
	m := fileModTime(t, filepath.Join(src, "a.bin"))
	if err := os.Chtimes(filepath.Join(dst, "a.bin"), m.Add(time.Second), m.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	asked := 0
	if _, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes,
		Confirm:  func(Plan) (bool, error) { asked++; return true, nil },
	}); err != nil {
		t.Fatal(err)
	}
	if asked != 0 {
		t.Fatalf("退回路径下容差内不应询问，实际 %d 次", asked)
	}
}

// 退回路径下目标超过容差更新时仍必须询问，避免索引丢失把闸门整个关掉。
func TestFallbackToleranceBeyondSlackConfirms(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(src, "a.bin"), rnd(16<<10, 62))
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(index.NewStore(state.Dir(dst)).Root(), "a.bin"+".idx")); err != nil {
		t.Fatal(err)
	}
	m := fileModTime(t, filepath.Join(src, "a.bin"))
	if err := os.Chtimes(filepath.Join(dst, "a.bin"), m.Add(3*time.Second), m.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	var got Plan
	_, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes,
		Confirm:  func(p Plan) (bool, error) { got = p; return false, nil },
	})
	if !errors.Is(err, ErrCancelled) {
		t.Fatalf("退回路径下超容差应要求确认，实际 %v", err)
	}
	if got.OverwriteFiles != 1 {
		t.Fatalf("退回路径应统计 1 个将被覆盖的文件，实际 %d", got.OverwriteFiles)
	}
}

// fileModTime 返回文件当前的修改时间。
func fileModTime(t *testing.T, p string) time.Time {
	t.Helper()
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return st.ModTime()
}

// 汇总方向闸门：源端最新修改时间整体早于目标端时必须确认。
// 构造逐文件判定全部安静的隔离场景：建镜像时源文件时间在未来，
// 随后源端内容更新但 mtime 回到当前——索引一致、无删除、无截短、无覆盖，
// 只有目录级汇总能发现输入整体比输出旧。
func TestReversedDirsAggregateConfirms(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(src, "a.bin"), rnd(16<<10, 71))
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(src, "a.bin"), future, future); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}); err != nil {
		t.Fatal(err)
	}
	// 源端内容更新，mtime 为当前时间，整体上早于目标端的未来时间戳
	write(t, filepath.Join(src, "a.bin"), rnd(16<<10, 72))
	var got Plan
	_, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes,
		Confirm:  func(p Plan) (bool, error) { got = p; return false, nil },
	})
	if !errors.Is(err, ErrCancelled) {
		t.Fatalf("输入整体早于输出时应要求确认，实际 %v", err)
	}
	if !got.ReversedDirs {
		t.Fatalf("应置位 ReversedDirs")
	}
	if got.OverwriteFiles != 0 || got.DeleteFiles != 0 || got.TruncateFiles != 0 {
		t.Fatalf("逐文件判定应全部安静：overwrite=%d delete=%d truncate=%d",
			got.OverwriteFiles, got.DeleteFiles, got.TruncateFiles)
	}
	if !strings.Contains(got.Summary(), "方向可疑") {
		t.Fatalf("摘要应提示输入目录整体较旧：\n%s", got.Summary())
	}
}

// 正常方向（源端更新）不触发汇总闸门，日常增量保持安静。
func TestReversedDirsSilentWhenSrcNewer(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(src, "a.bin"), rnd(16<<10, 73))
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(src, "a.bin"), rnd(16<<10, 74))
	asked := 0
	var got Plan
	if _, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes,
		Confirm:  func(p Plan) (bool, error) { asked++; got = p; return true, nil },
	}); err != nil {
		t.Fatal(err)
	}
	if asked != 0 {
		t.Fatalf("正常方向日常增量不应询问，实际 %d 次", asked)
	}
	if got.ReversedDirs {
		t.Fatalf("源端更新时不应置位 ReversedDirs")
	}
}

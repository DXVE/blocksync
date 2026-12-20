package mirror

import (
	"bytes"
	"context"
	"errors"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"blocksync/internal/index"
	"blocksync/internal/scan"
	"blocksync/internal/state"
)

const (
	tLB = int64(64 << 10)
	tSB = int64(4 << 10)
)

func rnd(n int, seed int64) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

func write(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func run(t *testing.T, src, dst string, dry bool) *Report {
	t.Helper()
	rep, err := Run(Options{
		Source: src, Target: dst,
		LB: tLB, SB: tSB,
		DryRun:   dry,
		Excludes: scan.DefaultExcludes,
	})
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func equalTrees(t *testing.T, a, b string) {
	t.Helper()
	read := func(root string) map[string][]byte {
		m := map[string][]byte{}
		err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			if rel == "." {
				return nil
			}
			if rel == ".blocksync" || filepath.Base(filepath.Dir(rel)) == ".blocksync" || rel == ".blocksync"+string(filepath.Separator) {
				if info.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if info.IsDir() {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			m[filepath.ToSlash(rel)] = b
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	ma, mb := read(a), read(b)
	if len(ma) != len(mb) {
		t.Fatalf("文件数不同: %d vs %d", len(ma), len(mb))
	}
	for k, va := range ma {
		vb, ok := mb[k]
		if !ok {
			t.Fatalf("目标缺少 %s", k)
		}
		if !bytes.Equal(va, vb) {
			t.Fatalf("内容不同: %s", k)
		}
	}
}

// 源文件在复制途中变短时必须报错，不能把缓冲区残留内容写进目标。
func TestCopyRangesDetectsShortSource(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	if err := os.WriteFile(src, bytes.Repeat([]byte("A"), 3000), 0o644); err != nil {
		t.Fatal(err)
	}
	ranges := []scan.Range{{Off: 0, Len: 4096}, {Off: 4096, Len: 904}}
	if err := copyRanges(context.Background(), src, dst, ranges, 5000, 0, nil); err == nil {
		t.Fatal("源文件短读应返回错误，实际静默写入了目标")
	}
}

func TestFirstSyncCopiesEverything(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "a.vmdk"), rnd(200*1024, 1))
	write(t, filepath.Join(src, "sub", "b.vmx"), []byte("hello"))

	rep := run(t, src, dst, false)
	if rep.FilesChanged != 2 {
		t.Fatalf("首次应复制 2 个文件，实际 %d", rep.FilesChanged)
	}
	equalTrees(t, src, dst)
}

// 内容一致时一个字节都不写；文件系统提供变更凭据且两侧均未变时不再读盘。
func TestSecondSyncWritesNothing(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	p := filepath.Join(src, "a.vmdk")
	write(t, p, rnd(300*1024, 2))
	run(t, src, dst, false)

	rep := run(t, src, dst, false)
	if rep.FilesChanged != 0 {
		t.Fatalf("无变化时不应写文件，实际 %d", rep.FilesChanged)
	}
	if rep.BytesWritten != 0 {
		t.Fatalf("无变化时不应写入，实际 %d", rep.BytesWritten)
	}
	if scan.QueryChangeStamp(context.Background(), p).Valid {
		if rep.BytesRead != 0 {
			t.Fatalf("有变更凭据时无变化同步不应读取任何数据，实际 %d", rep.BytesRead)
		}
	} else if rep.BytesRead == 0 {
		t.Fatal("无变更凭据时应整份读取两侧内容")
	}
}

func TestIncrementalWritesOnlyChangedBlocks(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	p := filepath.Join(src, "a.vmdk")
	orig := rnd(512*1024, 3)
	write(t, p, orig)
	run(t, src, dst, false)

	mod := append([]byte(nil), orig...)
	copy(mod[100000:100100], rnd(100, 9))
	write(t, p, mod)

	rep := run(t, src, dst, false)
	if rep.FilesChanged != 1 {
		t.Fatalf("应只有 1 个文件变化，实际 %d", rep.FilesChanged)
	}
	if rep.BytesWritten > 2*uint64(tSB) {
		t.Fatalf("写入量应接近一个细块，实际 %d", rep.BytesWritten)
	}
	equalTrees(t, src, dst)
}

func TestDryRunWritesNothing(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "a.vmdk"), rnd(100*1024, 4))

	rep := run(t, src, dst, true)
	if rep.FilesChanged != 1 {
		t.Fatalf("dry-run 也应报告将改动 1 个文件，实际 %d", rep.FilesChanged)
	}
	if ents, _ := os.ReadDir(dst); len(ents) != 0 {
		t.Fatalf("dry-run 不应写入任何内容，实际目标目录有 %d 项", len(ents))
	}
}

func TestDeleteMirrors(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "keep.vmdk"), rnd(50*1024, 5))
	write(t, filepath.Join(src, "drop.vmdk"), rnd(50*1024, 6))
	run(t, src, dst, false)

	if err := os.Remove(filepath.Join(src, "drop.vmdk")); err != nil {
		t.Fatal(err)
	}
	rep := run(t, src, dst, false)
	if rep.FilesDeleted != 1 {
		t.Fatalf("应删除 1 个文件，实际 %d", rep.FilesDeleted)
	}
	if _, err := os.Stat(filepath.Join(dst, "drop.vmdk")); !os.IsNotExist(err) {
		t.Fatal("目标端未删除")
	}
	equalTrees(t, src, dst)
}

func TestTargetModifiedExternally(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	orig := rnd(300*1024, 7)
	write(t, filepath.Join(src, "a.vmdk"), orig)
	write(t, filepath.Join(dst, "a.vmdk"), orig)
	run(t, src, dst, false)

	// 人为破坏目标端，索引随之过期
	bad := append([]byte(nil), orig...)
	copy(bad[5000:5100], rnd(100, 8))
	write(t, filepath.Join(dst, "a.vmdk"), bad)

	run(t, src, dst, false)
	equalTrees(t, src, dst)
}

func TestRoundTripBack(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	orig := rnd(256*1024, 10)
	write(t, filepath.Join(a, "disk.vmdk"), orig)
	run(t, a, b, false)

	// 在 a 侧改动并推到 b（模拟离开某个地点前）
	mod := append([]byte(nil), orig...)
	copy(mod[70000:70500], []byte("CHANGED-ON-THE-OTHER-SIDE"))
	write(t, filepath.Join(a, "disk.vmdk"), mod)
	if rep := run(t, a, b, false); rep.FilesChanged != 1 {
		t.Fatalf("应改动 1 个文件，实际 %d", rep.FilesChanged)
	}

	// 到另一端后反向同步：内容一致，一个字节都不写（源端仍会读取并重算哈希）
	rep := run(t, b, a, false)
	if rep.FilesChanged != 0 || rep.BytesWritten != 0 {
		t.Fatalf("反向同步应为空操作，实际改动 %d 个、写了 %d 字节", rep.FilesChanged, rep.BytesWritten)
	}
	equalTrees(t, a, b)
}

func TestVerifyAndSizeShrink(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	p := filepath.Join(src, "a.vmdk")
	orig := rnd(400*1024, 11)
	write(t, p, orig)
	run(t, src, dst, false)

	write(t, p, orig[:250*1024])
	rep, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes})
	if err != nil {
		t.Fatal(err)
	}
	if rep.FilesChanged != 1 {
		t.Fatalf("截断应计为 1 个改动，实际 %d", rep.FilesChanged)
	}
	st, err := os.Stat(filepath.Join(dst, "a.vmdk"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != 250*1024 {
		t.Fatalf("目标长度应为 250 KiB，实际 %d", st.Size())
	}
	equalTrees(t, src, dst)
}

func TestFirstSyncReadsSourceOnce(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	data := rnd(400*1024, 21)
	write(t, filepath.Join(src, "a.vmdk"), data)

	rep := run(t, src, dst, false)
	// 一遍读源并复制 + 写后复读校验，因此读取量约为两倍文件大小
	if rep.BytesRead < uint64(len(data)) || rep.BytesRead > 2*uint64(len(data)) {
		t.Fatalf("首次同步读取量应在一到两倍文件大小之间，实际 %d 字节", rep.BytesRead)
	}
	if rep.BytesWritten != uint64(len(data)) {
		t.Fatalf("首次同步写入量应为文件大小，实际 %d 字节", rep.BytesWritten)
	}
	equalTrees(t, src, dst)
}

func TestFirstSyncWithVerify(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	data := rnd(300*1024, 26)
	write(t, filepath.Join(src, "a.vmdk"), data)

	rep, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes})
	if err != nil {
		t.Fatal(err)
	}
	if rep.FilesChanged != 1 || rep.BytesWritten != uint64(len(data)) {
		t.Fatalf("首次同步应写入 1 个文件，实际改动 %d 个、写入 %d 字节", rep.FilesChanged, rep.BytesWritten)
	}
	equalTrees(t, src, dst)

	rep, err = Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes})
	if err != nil {
		t.Fatal(err)
	}
	if rep.FilesChanged != 0 || rep.BytesWritten != 0 {
		t.Fatalf("空操作不应写入，实际改动 %d、写 %d", rep.FilesChanged, rep.BytesWritten)
	}
}

func TestNoOpSyncKeepsIndexes(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "a.vmdk"), rnd(300*1024, 22))
	run(t, src, dst, false)

	fixed := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	var files []string
	// 只有目标侧保存索引，源端每轮重读，不再维护索引目录
	for _, root := range []string{dst} {
		idxRoot := filepath.Join(root, ".blocksync", "idx")
		err := filepath.Walk(idxRoot, func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return err
			}
			files = append(files, p)
			return os.Chtimes(p, fixed, fixed)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(files) == 0 {
		t.Fatal("未找到索引文件")
	}

	run(t, src, dst, false)
	for _, p := range files {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if !st.ModTime().Equal(fixed) {
			t.Fatalf("无变化同步不应重写索引: %s", p)
		}
	}
}

// 输出侧文件被外部改写后索引过期；两侧内容一致、本轮无数据写入时，
// 重扫结果仍须写回索引，否则 verify 将永远报告内容不符。
func TestStaleIndexHealedWithoutWrite(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	data := rnd(300*1024, 33)
	write(t, filepath.Join(src, "a.bin"), data)
	run(t, src, dst, false)

	// 两侧同步改成同一份新内容，输出侧索引仍停留在旧内容
	newData := rnd(300*1024, 34)
	write(t, filepath.Join(src, "a.bin"), newData)
	write(t, filepath.Join(dst, "a.bin"), newData)

	rep := run(t, src, dst, false)
	if rep.FilesChanged != 0 || rep.BytesWritten != 0 {
		t.Fatalf("内容一致时不应写数据，实际改动 %d 个、写入 %d 字节", rep.FilesChanged, rep.BytesWritten)
	}
	idx, err := index.NewStore(state.Dir(dst)).Load("a.bin")
	if err != nil {
		t.Fatal(err)
	}
	res, err := scan.ScanFull(context.Background(), filepath.Join(dst, "a.bin"), tLB, tSB, 2)
	if err != nil {
		t.Fatal(err)
	}
	if !idx.EqualContent(res.New) {
		t.Fatal("无写入的同步应把重扫结果写回索引")
	}
}

func TestMissingTargetIndexDoesNotRewrite(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	data := rnd(300*1024, 24)
	write(t, filepath.Join(src, "a.vmdk"), data)
	run(t, src, dst, false)

	if err := os.RemoveAll(filepath.Join(dst, ".blocksync", "idx")); err != nil {
		t.Fatal(err)
	}
	rep := run(t, src, dst, false)
	if rep.FilesChanged != 0 || rep.BytesWritten != 0 {
		t.Fatalf("目标索引缺失不应改写目标，实际改动 %d 个、写入 %d 字节", rep.FilesChanged, rep.BytesWritten)
	}
	// 两侧每轮整份读取，索引缺失不影响读取量
	if rep.BytesRead != 2*uint64(len(data)) {
		t.Fatalf("两侧每轮整份读取应各读一遍，实际 %d 字节", rep.BytesRead)
	}
	if rep := run(t, src, dst, false); rep.BytesWritten != 0 {
		t.Fatalf("索引缺失且无变化时也不应写入，实际写入 %d", rep.BytesWritten)
	}
}

// 旧版或损坏的索引不能影响同步：本轮按真实内容重扫，并在无数据写入时重建索引。
func TestCorruptIndexIsRebuiltWithoutDataWrite(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	data := rnd(300*1024, 27)
	write(t, filepath.Join(src, "a.bin"), data)
	run(t, src, dst, false)

	idxPath := filepath.Join(dst, ".blocksync", "idx", "a.bin.idx")
	if err := os.WriteFile(idxPath, []byte("BLKIDX2\x00broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep := run(t, src, dst, false)
	if rep.FilesChanged != 0 || rep.BytesWritten != 0 {
		t.Fatalf("索引损坏不应触发数据写入，实际改动 %d 个、写入 %d 字节", rep.FilesChanged, rep.BytesWritten)
	}
	idx, err := index.NewStore(state.Dir(dst)).Load("a.bin")
	if err != nil {
		t.Fatalf("同步后应重建索引: %v", err)
	}
	res, err := scan.ScanFull(context.Background(), filepath.Join(dst, "a.bin"), tLB, tSB, 2)
	if err != nil {
		t.Fatal(err)
	}
	if !idx.EqualContent(res.New) {
		t.Fatal("重建后的索引应与磁盘内容一致")
	}
}

func TestIndexesNotRewrittenAfterUpdate(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	p := filepath.Join(src, "a.vmdk")
	orig := rnd(300*1024, 25)
	write(t, p, orig)
	run(t, src, dst, false)

	mod := append([]byte(nil), orig...)
	copy(mod[1000:1100], []byte("changed"))
	write(t, p, mod)
	if rep := run(t, src, dst, false); rep.FilesChanged != 1 {
		t.Fatalf("应改动 1 个文件，实际 %d", rep.FilesChanged)
	}

	fixed := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	var files []string
	// 只有目标侧保存索引，源端每轮重读，不再维护索引目录
	for _, root := range []string{dst} {
		idxRoot := filepath.Join(root, ".blocksync", "idx")
		err := filepath.Walk(idxRoot, func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return err
			}
			files = append(files, p)
			return os.Chtimes(p, fixed, fixed)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if rep := run(t, src, dst, false); rep.FilesChanged != 0 || rep.BytesWritten != 0 {
		t.Fatalf("增量同步后的空操作不应写入，实际改动 %d、写 %d", rep.FilesChanged, rep.BytesWritten)
	}
	for _, p := range files {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if !st.ModTime().Equal(fixed) {
			t.Fatalf("增量同步后的空操作不应重写索引: %s", p)
		}
	}
}

// 哈希计算行后紧跟同号结果行；真同步在结果行后补同号完成行，dry-run 不补。
func TestProgressLinesGetDoneMarker(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	write(t, filepath.Join(src, "a.bin"), rnd(200<<10, 1))
	write(t, filepath.Join(src, "b.bin"), rnd(100<<10, 2))
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}

	check := func(dry bool) {
		var out bytes.Buffer
		if _, err := Run(Options{
			Source: src, Target: dst, LB: tLB, SB: tSB,
			DryRun: dry, Excludes: scan.DefaultExcludes, Out: &out,
		}); err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		results, calcs, done, verifies := 0, 0, 0, 0
		for i := 0; i < len(lines); i++ {
			m := ProgressPattern.FindStringSubmatch(lines[i])
			if m == nil {
				continue
			}
			status := strings.TrimSpace(m[3])
			var next []string
			if i+1 < len(lines) {
				next = ProgressPattern.FindStringSubmatch(lines[i+1])
			}
			switch {
			case strings.HasPrefix(status, CalcMarker), strings.HasPrefix(status, CopyMarker):
				if next == nil || next[1] != m[1] || strings.HasPrefix(strings.TrimSpace(next[3]), DoneMarker) {
					t.Fatalf("读取行后应紧跟同号结果行，实际输出:\n%s", out.String())
				}
				calcs++
			case strings.HasPrefix(status, DoneMarker):
				done++
			case strings.HasPrefix(status, VerifyMarker):
				verifies++
			default:
				results++
				if dry {
					continue
				}
				// 结果行之后可能还有「校验」行，完成行在其后
				nextDone := next
				if next != nil && strings.HasPrefix(strings.TrimSpace(next[3]), VerifyMarker) && i+2 < len(lines) {
					nextDone = ProgressPattern.FindStringSubmatch(lines[i+2])
				}
				if nextDone == nil || !strings.HasPrefix(strings.TrimSpace(nextDone[3]), DoneMarker) || nextDone[1] != m[1] {
					t.Fatalf("进度行后应紧跟同号完成行，实际输出:\n%s", out.String())
				}
			}
		}
		if results != 2 || calcs != 2 {
			t.Fatalf("dry=%v 时应有 2 个结果行与 2 个哈希计算行，实际 %d / %d，输出:%v", dry, results, calcs, out.String())
		}
		// 真同步每次写入后追加一条校验行，dry-run 没有写入
		if !dry && verifies != 2 {
			t.Fatalf("真同步应有 2 条校验行，实际 %d，输出:%v", verifies, out.String())
		}
		if dry && done != 0 {
			t.Fatalf("dry-run 不应输出完成行，实际 %d 行，输出:\n%s", done, out.String())
		}
		if !dry && done != 2 {
			t.Fatalf("真同步应有 2 个完成行，实际 %d，输出:\n%s", done, out.String())
		}
	}
	check(true)
	check(false)
}

// 内容一致时应报告「无变化」且不写入；源端仍会整份读取并重算哈希。
func TestNoChangeReportsNoWrite(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "a.vmdk"), rnd(120<<10, 3))
	run(t, src, dst, false)

	var out bytes.Buffer
	rep, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes, Out: &out,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.BytesWritten != 0 || rep.FilesChanged != 0 {
		t.Fatalf("内容一致时不应写入，实际改动 %d、写 %d", rep.FilesChanged, rep.BytesWritten)
	}
	if !strings.Contains(out.String(), "无变化") {
		t.Fatalf("应报告无变化：%v", out.String())
	}
	if strings.Contains(out.String(), VerifyMarker) {
		t.Fatalf("未写入时不应出现校验行：%v", out.String())
	}
}

// 逐文件行的状态与说明按约定排版；变短与清空并入更新。
func TestProgressLineFormat(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	p := filepath.Join(src, "a.bin")
	data := rnd(200<<10, 31)
	write(t, p, data)

	runOut := func() string {
		var out bytes.Buffer
		if _, err := Run(Options{
			Source: src, Target: dst, LB: tLB, SB: tSB,
			Excludes: scan.DefaultExcludes, Out: &out,
		}); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}

	first := runOut()
	// 新增文件没有比对对象，这一遍读就是复制本身，状态词用「复制」
	if want := "[1/1] " + CopyMarker + "  a.bin  " + scan.FormatSize(uint64(len(data))); !strings.Contains(first, want) {
		t.Fatalf("缺少复制行 %q，实际输出:\n%s", want, first)
	}
	if want := "[1/1] 新增  a.bin  " + scan.FormatSize(uint64(len(data))); !strings.Contains(first, want) {
		t.Fatalf("新增行应只写文件体积 %q，实际输出:\n%s", want, first)
	}

	mod := append([]byte(nil), data...)
	copy(mod[1000:1100], []byte("changed"))
	write(t, p, mod)
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(p, future, future); err != nil {
		t.Fatal(err)
	}
	second := runOut()
	if want := "[1/1] 更新  a.bin  变化 "; !strings.Contains(second, want) {
		t.Fatalf("更新行应在路径后给出原因与变化量 %q，实际输出:\n%s", want, second)
	}
	if strings.Contains(second, "变化块") || strings.Contains(second, "文件共") {
		t.Fatalf("旧的说明写法不应再出现，实际输出:\n%s", second)
	}
}

// 变短且剩余内容一致时只需截断，状态仍归入更新。
func TestTruncateLineFormat(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	p := filepath.Join(src, "b.bin")
	data := rnd(200<<10, 32)
	write(t, p, data)
	run(t, src, dst, false)

	if err := os.WriteFile(p, data[:100<<10], 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes, Out: &out,
	}); err != nil {
		t.Fatal(err)
	}
	if want := "[1/1] 更新  b.bin  截断到 100.0 KiB"; !strings.Contains(out.String(), want) {
		t.Fatalf("变短应归入更新并给出截断说明 %q，实际输出:\n%s", want, out.String())
	}
}

// 空文件不会实际读盘，不输出哈希计算行。
func TestEmptyFileNoCalcLine(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "empty.bin"), nil)

	var out bytes.Buffer
	if _, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes, Out: &out,
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), CalcMarker) {
		t.Fatalf("空文件不应输出哈希计算行，实际输出:\n%s", out.String())
	}
}

// 有变更凭据时只读变化的源文件，写入区间与写后校验均只针对该区间。
func TestBytesReadIncludesRangesAndVerify(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	p := filepath.Join(src, "a.vmdk")
	data := rnd(200<<10, 33)
	write(t, p, data)
	run(t, src, dst, false)

	mod := append([]byte(nil), data...)
	copy(mod[1000:1100], []byte("changed"))
	write(t, p, mod)
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(p, future, future); err != nil {
		t.Fatal(err)
	}

	rep, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes,
	})
	if err != nil {
		t.Fatal(err)
	}
	if scan.QueryChangeStamp(context.Background(), p).Valid {
		want := uint64(len(mod)) + 2*uint64(tSB)
		if rep.BytesRead != want {
			t.Fatalf("读取应只包含源扫描、区间读取与区间校验，期望 %d，实际 %d", want, rep.BytesRead)
		}
	} else if rep.BytesRead < 2*uint64(len(mod)) {
		t.Fatalf("无变更凭据时应整份读取并整份校验，实际 %d 字节", rep.BytesRead)
	}
	if rep.BytesWritten > 2*uint64(tSB) {
		t.Fatalf("写入量应接近一个细块，实际 %d 字节", rep.BytesWritten)
	}
}

// 逐文件结果行必须一次写出：stdout 与 stderr 由不同协程落盘，分段写会被另一路插入。
func TestProgressLineWrittenInOneCall(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	write(t, filepath.Join(src, "a.bin"), rnd(20<<10, 21))
	write(t, filepath.Join(src, "b.bin"), rnd(8<<10, 22))
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}

	w := &writeRecorder{}
	if _, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		DryRun: true, Excludes: scan.DefaultExcludes, Out: w,
	}); err != nil {
		t.Fatal(err)
	}
	for _, call := range w.calls {
		if !strings.HasPrefix(call, "[") {
			continue
		}
		if !strings.HasSuffix(call, "\n") {
			t.Fatalf("逐文件行被拆成多次写出：%q", call)
		}
	}
}

// writeRecorder 记录每次 Write 的完整参数，用于检查一行是否一次写出。
type writeRecorder struct{ calls []string }

func (w *writeRecorder) Write(p []byte) (int, error) {
	w.calls = append(w.calls, string(p))
	return len(p), nil
}

// 写后校验开始前必须出一行提示：整份重读可能持续数分钟，期间不能没有任何输出。
func TestVerifyEmitsProgressLine(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	write(t, filepath.Join(src, "a.bin"), rnd(16<<10, 31))
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if _, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB,
		Excludes: scan.DefaultExcludes, Out: &out,
	}); err != nil {
		t.Fatal(err)
	}
	want := "[1/1] " + VerifyMarker + "  a.bin  " + scan.FormatSize(16<<10)
	if !strings.Contains(out.String(), want) {
		t.Fatalf("校验前应输出提示行 %q，实际输出:\n%s", want, out.String())
	}
	// 校验行必须排在结果行之后、完成行之前
	text := out.String()
	iVerify := strings.Index(text, VerifyMarker)
	iResult := strings.Index(text, "] 新增  a.bin")
	iDone := strings.Index(text, "] 完成  a.bin")
	if !(iResult >= 0 && iResult < iVerify && iVerify < iDone) {
		t.Fatalf("校验行位置不符（result=%d verify=%d done=%d）:\n%s", iResult, iVerify, iDone, text)
	}
}

// 目标内容在大小与 mtime 不变的情况下被改写时，同步每轮重扫目标，
// 仍必须发现差异并写回。
func TestRescansTargetDrift(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	data := rnd(200<<10, 91)
	write(t, filepath.Join(src, "a.bin"), data)
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}); err != nil {
		t.Fatal(err)
	}

	dstFile := filepath.Join(dst, "a.bin")
	st, err := os.Stat(dstFile)
	if err != nil {
		t.Fatal(err)
	}
	// 模拟保时间戳的外部改写：等长、mtime 不变
	bad := append([]byte(nil), data...)
	copy(bad[:1024], rnd(1024, 92))
	if err := os.WriteFile(dstFile, bad, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(dstFile, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}

	// 重扫目标必须发现保时间戳改写并修复
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(dstFile); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("应重扫目标并修复漂移: err=%v", err)
	}
}

// 源文件在大小与 mtime 不变的情况下被改写时，仍必须按细块哈希发现差异并写回。
func TestSourceRewriteWithSameMtimeStillWrites(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	srcFile := filepath.Join(src, "a.bin")
	data := rnd(200<<10, 93)
	write(t, srcFile, data)
	if _, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes}); err != nil {
		t.Fatal(err)
	}

	st, err := os.Stat(srcFile)
	if err != nil {
		t.Fatal(err)
	}
	bad := append([]byte(nil), data...)
	copy(bad[4096:5120], rnd(1024, 94))
	write(t, srcFile, bad)
	if err := os.Chtimes(srcFile, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}

	rep, err := Run(Options{Source: src, Target: dst, LB: tLB, SB: tSB, Excludes: scan.DefaultExcludes})
	if err != nil {
		t.Fatal(err)
	}
	if rep.FilesChanged != 1 || rep.BytesWritten == 0 {
		t.Fatalf("保时间戳的源改写应被发现并写回，实际改动 %d 个、写入 %d 字节", rep.FilesChanged, rep.BytesWritten)
	}
	equalTrees(t, src, dst)
}

// 上下文已取消时 Run 直接返回 ErrAborted，不做任何写入。
func TestRunCanceledContext(t *testing.T) {
	root := t.TempDir()
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	if err := os.MkdirAll(a, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(b, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Run(Options{Source: a, Target: b, LB: tLB, SB: tSB, Ctx: ctx})
	if !errors.Is(err, ErrAborted) {
		t.Fatalf("取消的运行应返回 ErrAborted，得到 %v", err)
	}
}

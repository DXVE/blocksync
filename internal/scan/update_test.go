package scan

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 增量写入只改变化细块，目标内容、索引与变更区间必须与按旧内容套用区间一致。
func TestCopyChangesWritesChangedSpans(t *testing.T) {
	for _, workers := range []int{1, 4} {
		root := t.TempDir()
		src := filepath.Join(root, "src.bin")
		dst := filepath.Join(root, "dst.bin")
		orig := rndBytes(5*int(testLB)+123, int64(100+workers))
		writeFile(t, src, orig)
		writeFile(t, dst, orig)
		oldRes, err := ScanFull(context.Background(), src, testLB, testSB, workers)
		if err != nil {
			t.Fatal(err)
		}
		cur := append([]byte(nil), orig...)
		copy(cur[1000:1400], []byte("changed-inside-first-block"))
		copy(cur[2*testLB+testSB+17:2*testLB+2*testSB], rndBytes(int(testSB-17), 101))
		cur = append(cur, rndBytes(4096, 102)...)
		writeFile(t, src, cur)

		df, err := OpenFile(context.Background(), dst, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		res, err := CopyChanges(context.Background(), src, df, oldRes.New, testLB, testSB, workers)
		if err != nil {
			df.Close()
			t.Fatal(err)
		}
		if err := df.Close(); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(dst)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, cur) {
			t.Fatalf("workers=%d 目标内容与源不一致", workers)
		}
		if applied := applyRanges(orig, cur, res.Ranges); !bytes.Equal(applied, cur) {
			t.Fatalf("workers=%d 区间应用结果与源不一致", workers)
		}
		var written uint64
		for _, r := range res.Ranges {
			written += r.Len
		}
		if res.WrittenBytes != written || written == 0 || written == uint64(len(cur)) {
			t.Fatalf("workers=%d 写入统计异常: %d / 区间 %d，文件 %d", workers, res.WrittenBytes, written, len(cur))
		}
		full, err := ScanFull(context.Background(), dst, testLB, testSB, workers)
		if err != nil {
			t.Fatal(err)
		}
		if !res.New.EqualContent(full.New) {
			t.Fatalf("workers=%d 增量索引与目标内容索引不一致", workers)
		}
	}
}

// 内容与长度均未变化时不得截断、落盘或改写目标修改时间。
func TestCopyChangesNoChangeTouchesNothing(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src.bin")
	dst := filepath.Join(root, "dst.bin")
	data := rndBytes(3*int(testLB)+77, 111)
	writeFile(t, src, data)
	writeFile(t, dst, data)
	oldRes, err := ScanFull(context.Background(), src, testLB, testSB, 2)
	if err != nil {
		t.Fatal(err)
	}
	sentinel := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(dst, sentinel, sentinel); err != nil {
		t.Fatal(err)
	}
	df, err := OpenFile(context.Background(), dst, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	res, err := CopyChanges(context.Background(), src, df, oldRes.New, testLB, testSB, 4)
	if err != nil {
		df.Close()
		t.Fatal(err)
	}
	if err := df.Close(); err != nil {
		t.Fatal(err)
	}
	if len(res.Ranges) != 0 || res.WrittenBytes != 0 {
		t.Fatalf("无变化不应产生写入: %d 段 %d 字节", len(res.Ranges), res.WrittenBytes)
	}
	st, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().Equal(sentinel) {
		t.Fatalf("无变化不应改写目标修改时间: %v", st.ModTime())
	}
}

// 源文件清空时必须把目标截断为零并还原源修改时间。
func TestCopyChangesTruncatesToEmpty(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src.bin")
	dst := filepath.Join(root, "dst.bin")
	orig := rndBytes(2*int(testLB), 121)
	writeFile(t, src, orig)
	writeFile(t, dst, orig)
	oldRes, err := ScanFull(context.Background(), src, testLB, testSB, 2)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, src, nil)
	sentinel := time.Date(2021, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := os.Chtimes(src, sentinel, sentinel); err != nil {
		t.Fatal(err)
	}
	df, err := OpenFile(context.Background(), dst, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	res, err := CopyChanges(context.Background(), src, df, oldRes.New, testLB, testSB, 2)
	if err != nil {
		df.Close()
		t.Fatal(err)
	}
	if err := df.Close(); err != nil {
		t.Fatal(err)
	}
	if len(res.Ranges) != 0 || res.WrittenBytes != 0 {
		t.Fatalf("清空不应产生区间写入: %d 段 %d 字节", len(res.Ranges), res.WrittenBytes)
	}
	st, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != 0 || !st.ModTime().Equal(sentinel) {
		t.Fatalf("目标应截断为零并还原时间: size=%d mtime=%v", st.Size(), st.ModTime())
	}
}

package scan

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// 写入区间内任一块不一致都必须报错；区间外不属于本次校验范围。
func TestVerifyRangesChecksOnlyWrittenRange(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	data := make([]byte, 4*testSB)
	for i := range data {
		data[i] = byte(i)
	}
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := ScanFull(context.Background(), src, testLB, testSB, 1)
	if err != nil {
		t.Fatal(err)
	}
	ranges := []Range{{Off: uint64(testSB), Len: uint64(testSB)}}

	h, err := OpenFile(context.Background(), dst, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	n, err := h.VerifyRanges(res.New, ranges, 2)
	if err != nil {
		t.Fatalf("未改动时应通过: %v", err)
	}
	if n != uint64(testSB) {
		t.Fatalf("应只读取写入区间 %d 字节，实际 %d", testSB, n)
	}

	// 区间外改动不影响本次区间校验结论。
	bad := append([]byte(nil), data...)
	bad[0] ^= 0xFF
	if err := os.WriteFile(dst, bad, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := h.VerifyRanges(res.New, ranges, 2); err != nil {
		t.Fatalf("区间外改动不应影响区间校验: %v", err)
	}

	// 区间内改动必须报错。
	bad[testSB] ^= 0xFF
	if err := os.WriteFile(dst, bad, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := h.VerifyRanges(res.New, ranges, 2); err == nil {
		t.Fatal("写入区间内篡改必须被校验发现")
	}
}

// 训练尾块不足一个细块时，校验长度按源索引的实际块长计算。
func TestVerifyRangesHandlesTailBlock(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	data := make([]byte, testSB+1234)
	for i := range data {
		data[i] = byte(i * 3)
	}
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := ScanFull(context.Background(), src, testLB, testSB, 1)
	if err != nil {
		t.Fatal(err)
	}
	h, err := OpenFile(context.Background(), dst, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	ranges := []Range{{Off: uint64(testSB), Len: 1234}}
	if _, err := h.VerifyRanges(res.New, ranges, 2); err != nil {
		t.Fatalf("尾块校验应通过: %v", err)
	}
}

// 跨多个 4MiB 校验块与不连续区间时，并行校验仍按源索引逐细块核对。
func TestVerifyRangesParallelMultipleChunks(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	size := int(5<<20 + testSB + 1234)
	data := rndBytes(size, 131)
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := ScanFull(context.Background(), src, testLB, testSB, 4)
	if err != nil {
		t.Fatal(err)
	}
	ranges := []Range{
		{Off: 3 << 20, Len: 2 << 20},
		{Off: uint64(5 << 20), Len: uint64(testSB + 1234)},
	}
	h, err := OpenFile(context.Background(), dst, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	n, err := h.VerifyRanges(res.New, ranges, 4)
	if err != nil {
		t.Fatalf("多块并行校验应通过: %v", err)
	}
	if want := ranges[0].Len + ranges[1].Len; n != want {
		t.Fatalf("读取字节数错误: 期望 %d，实际 %d", want, n)
	}
	bad := append([]byte(nil), data...)
	bad[5<<20+testSB+100] ^= 0xFF
	if err := os.WriteFile(dst, bad, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := h.VerifyRanges(res.New, ranges, 4); err == nil {
		t.Fatal("区间内第二段校验块被篡改时必须报错")
	}
}

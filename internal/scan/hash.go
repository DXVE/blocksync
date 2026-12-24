// 并行细块哈希与差异区间计算；一次读取按细块求哈希，直接比较细块定位变化。
package scan

import (
	"bytes"
	"context"
	"os"
	"runtime"

	"blocksync/internal/index"
)

// Range 源文件中的一段变更区间。
type Range struct {
	Off uint64
	Len uint64
}

// Result 一次扫描的结果。
type Result struct {
	New          *index.File
	Ranges       []Range
	ScannedBytes uint64
}

type lbHashes struct {
	idx int64
	sb  []byte // 该读取块内全部细块哈希
}

// ValidateBlocks 校验块参数合法性。
func ValidateBlocks(lb, sb int64) bool {
	return lb > 0 && sb > 0 && lb > sb && lb%sb == 0
}

// Workers 返回并行哈希的线程数：n 非正时取 CPU 核数。
func Workers(n int) int {
	if n > 0 {
		return n
	}
	return runtime.NumCPU()
}

func mapLBs(f *File, size, lb, sb int64, workers int, fn func(*lbHashes)) error {
	nLB := index.BlockCount(size, lb)
	if nLB == 0 {
		return nil
	}
	specs := make([]chunkSpec, nLB)
	for i := int64(0); i < nLB; i++ {
		off := i * lb
		n := lb
		if off+n > size {
			n = size - off
		}
		specs[i] = chunkSpec{off: off, n: n}
	}
	err := hashPipeline(f.ctx, f, specs, sb, workers, func(off, n int64, _ []byte, hashes []byte) error {
		fn(&lbHashes{idx: off / lb, sb: hashes})
		return nil
	})
	if err != nil {
		return err
	}
	_, err = f.Stat()
	return err
}

// ScanFull 单遍扫描整个文件，产出完整索引，并把整个文件视为变更。
func ScanFull(ctx context.Context, p string, lb, sb int64, workers int) (*Result, error) {
	f, err := OpenFileSequential(ctx, p, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := st.Size()
	nf := index.New(uint32(lb), uint32(sb), uint64(size), st.ModTime().UnixNano())
	if size == 0 {
		return &Result{New: nf}, nil
	}

	perLB := lb / sb
	err = mapLBs(f, size, lb, sb, workers, func(h *lbHashes) {
		base := h.idx * perLB * index.HashLen
		end := base + int64(len(h.sb))
		if end > int64(len(nf.SBHashes)) {
			end = int64(len(nf.SBHashes))
		}
		if base < end {
			copy(nf.SBHashes[base:end], h.sb)
		}
	})
	if err != nil {
		return nil, err
	}
	return &Result{
		New:          nf,
		Ranges:       []Range{{Off: 0, Len: uint64(size)}},
		ScannedBytes: uint64(size),
	}, nil
}

// ScanDiff 与旧索引比对，返回变更区间与新的完整索引。
func ScanDiff(ctx context.Context, p string, lb, sb int64, old *index.File, workers int) (*Result, error) {
	res, err := ScanFull(ctx, p, lb, sb, workers)
	if err != nil {
		return nil, err
	}
	res.Ranges = Diff(res.New, old)
	return res, nil
}

// Diff 计算 cur 相对 old 的变化区间；old 为空或块参数不一致时整个文件视为变化。
// 区间按细块对齐，相邻变化细块合并为连续区间。
func Diff(cur, old *index.File) []Range {
	if cur == nil || cur.Size == 0 {
		return nil
	}
	if old == nil || old.LB != cur.LB || old.SB != cur.SB {
		return []Range{{Off: 0, Len: cur.Size}}
	}
	size := int64(cur.Size)
	sb := int64(cur.SB)
	nSB := cur.NSB()
	oldN := old.NSB()
	var ranges []Range
	var runStart, runEnd int64 = -1, 0
	flush := func() {
		if runStart >= 0 {
			ranges = append(ranges, Range{Off: uint64(runStart), Len: uint64(runEnd - runStart)})
			runStart = -1
		}
	}
	for idx := int64(0); idx < nSB; idx++ {
		off := idx * sb
		sn := sb
		if off+sn > size {
			sn = size - off
		}
		changed := idx >= oldN || !bytes.Equal(old.SBHash(idx), cur.SBHash(idx))
		if changed {
			if runStart < 0 {
				runStart = off
			}
			runEnd = off + sn
		} else {
			flush()
		}
	}
	flush()
	return ranges
}

// Compare 用完整索引与已存索引逐块比较，返回不一致的细块数量。
func Compare(a, b *index.File) (diffSB int64) {
	if a == nil || b == nil || a.LB != b.LB || a.SB != b.SB || a.Size != b.Size {
		return -1
	}
	n := a.NSB()
	if b.NSB() < n {
		n = b.NSB()
	}
	for i := int64(0); i < n; i++ {
		if !bytes.Equal(a.SBHash(i), b.SBHash(i)) {
			diffSB++
		}
	}
	if a.NSB() != b.NSB() {
		return -1
	}
	return diffSB
}

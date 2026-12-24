// 增量更新：扫描源文件、对比旧索引并顺序写入变化区间，避免复制阶段重读源文件。
package scan

import (
	"bytes"
	"context"
	"os"
	"time"

	"blocksync/internal/index"
)

// UpdateResult 一次增量扫描写入的结果。
type UpdateResult struct {
	New          *index.File
	Ranges       []Range
	ScannedBytes uint64
	WrittenBytes uint64
}

// CopyChanges 读取源文件并生成新索引，把与旧索引不同的细块直接写入已打开的 dst。
// 有写入或源长度变化时，按源长度截断、落盘并还原修改时间；无变化且长度相同时不改动目标。
func CopyChanges(ctx context.Context, srcPath string, dst *File, old *index.File, lb, sb int64, workers int) (*UpdateResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sf, err := OpenFileSequential(ctx, srcPath, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer sf.Close()
	st, err := sf.Stat()
	if err != nil {
		return nil, err
	}
	size := st.Size()
	nf := index.New(uint32(lb), uint32(sb), uint64(size), st.ModTime().UnixNano())
	var ranges []Range
	wrote := false
	if size > 0 {
		perLB := lb / sb
		nLB := index.BlockCount(size, lb)
		specs := make([]chunkSpec, nLB)
		for i := int64(0); i < nLB; i++ {
			off := i * lb
			n := lb
			if off+n > size {
				n = size - off
			}
			specs[i] = chunkSpec{off: off, n: n}
		}
		sameBlocks := old != nil && old.LB == uint32(lb) && old.SB == uint32(sb)
		err = hashPipeline(ctx, sf, specs, sb, workers, func(off, n int64, data, hashes []byte) error {
			base := (off / lb) * perLB * index.HashLen
			end := base + int64(len(hashes))
			if end > int64(len(nf.SBHashes)) {
				end = int64(len(nf.SBHashes))
			}
			if base < end {
				copy(nf.SBHashes[base:end], hashes[:end-base])
			}
			count := int64(len(hashes) / index.HashLen)
			changedStart := int64(-1)
			writeSpan := func(start, end int64) error {
				if end <= start {
					return nil
				}
				ranges = appendRange(ranges, off+start, end-start)
				if _, err := dst.WriteAt(data[start:end], off+start); err != nil {
					return err
				}
				wrote = true
				return nil
			}
			for j := int64(0); j < count; j++ {
				local := j * sb
				sbEnd := local + sb
				if sbEnd > n {
					sbEnd = n
				}
				idx := (off + local) / sb
				changed := !sameBlocks || idx >= old.NSB() ||
					!bytes.Equal(hashes[j*index.HashLen:(j+1)*index.HashLen], old.SBHash(idx))
				if changed {
					if changedStart < 0 {
						changedStart = local
					}
					continue
				}
				if changedStart >= 0 {
					if err := writeSpan(changedStart, local); err != nil {
						return err
					}
					changedStart = -1
				}
			}
			if changedStart >= 0 {
				if err := writeSpan(changedStart, n); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if wrote || old == nil || uint64(size) != old.Size {
		if err := dst.Truncate(size); err != nil {
			return nil, err
		}
		if err := dst.Sync(); err != nil {
			return nil, err
		}
		if mtimeNano := nf.MtimeNano; mtimeNano != 0 {
			if err := dst.SetModTime(time.Unix(0, mtimeNano)); err != nil {
				return nil, err
			}
		}
	}
	var written uint64
	for _, r := range ranges {
		written += r.Len
	}
	return &UpdateResult{
		New:          nf,
		Ranges:       ranges,
		ScannedBytes: uint64(size),
		WrittenBytes: written,
	}, nil
}

func appendRange(ranges []Range, off, n int64) []Range {
	if n <= 0 {
		return ranges
	}
	start := uint64(off)
	if len(ranges) > 0 {
		last := &ranges[len(ranges)-1]
		if last.Off+last.Len == start {
			last.Len += uint64(n)
			return ranges
		}
	}
	return append(ranges, Range{Off: start, Len: uint64(n)})
}

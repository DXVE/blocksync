// 单遍复制整个文件并生成细块索引：一次读取同时计算细块哈希与写入目标。
package scan

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"time"

	"blocksync/internal/index"
)

// CopyFull 把 src 复制到 dst，并在同一遍读取中生成索引；返回的索引与 ScanFull 结果一致。
// 大文件通过读取、并行哈希与顺序写出流水线重叠三个阶段。
func CopyFull(ctx context.Context, src, dst string, lb, sb int64, workers int) (*index.File, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sf, err := OpenFileSequential(cctx, src, os.O_RDONLY, 0)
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
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return nil, err
	}
	df, err := OpenFileSequential(cctx, dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	defer df.Close()

	if size == 0 {
		// 空文件直接走尾部 Truncate/Sync
	} else if size <= lb {
		// 单块小文件不起流水线，避免协程调度开销
		buf := GetBuffer(int(size))
		defer PutBuffer(buf)
		if _, err := io.ReadFull(sf, buf[:size]); err != nil {
			return nil, err
		}
		hashInto(buf[:size], sb, nf.SBHashes)
		if _, err := df.WriteAt(buf[:size], 0); err != nil {
			return nil, err
		}
	} else {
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
		err := hashPipeline(cctx, sf, specs, sb, workers, func(off, n int64, data, hashes []byte) error {
			base := (off / lb) * perLB * index.HashLen
			end := base + int64(len(hashes))
			if end > int64(len(nf.SBHashes)) {
				end = int64(len(nf.SBHashes))
			}
			if base < end {
				copy(nf.SBHashes[base:end], hashes[:end-base])
			}
			_, err := df.WriteAt(data[:n], off)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	if err := df.Truncate(size); err != nil {
		return nil, err
	}
	if err := df.Sync(); err != nil {
		return nil, err
	}
	if err := df.Close(); err != nil {
		return nil, err
	}
	t := time.Unix(0, nf.MtimeNano)
	_ = os.Chtimes(dst, t, t)
	return nf, nil
}

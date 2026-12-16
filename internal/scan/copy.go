// 单遍复制整个文件并生成细块索引：一次读取同时计算细块哈希与写入目标。
package scan

import (
	"context"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"time"

	"blocksync/internal/index"
)

// CopyFull 把 src 复制到 dst，并在同一遍读取中生成索引；返回的索引与 ScanFull 结果一致。
// 大文件把读源与算哈希放到生产者协程、写目标放在消费者协程，双缓冲重叠两段。
func CopyFull(ctx context.Context, src, dst string, lb, sb int64) (*index.File, error) {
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

	perLB := lb / sb
	if size == 0 {
		// 空文件直接走尾部 Truncate/Sync
	} else if size <= lb {
		// 单块小文件不起流水线，避免协程与双缓冲开销
		buf := GetBuffer(int(lb))
		defer PutBuffer(buf)
		if _, err := io.ReadFull(sf, buf[:size]); err != nil {
			return nil, err
		}
		for j := int64(0); j < perLB; j++ {
			so := j * sb
			if so >= size {
				break
			}
			sn := sb
			if so+sn > size {
				sn = size - so
			}
			sh := sha256.Sum256(buf[so : so+sn])
			pos := j * index.HashLen
			if pos+int64(index.HashLen) <= int64(len(nf.SBHashes)) {
				copy(nf.SBHashes[pos:], sh[:])
			}
		}
		if _, err := df.WriteAt(buf[:size], 0); err != nil {
			return nil, err
		}
	} else {
		const inflight = 2
		type chunk struct {
			off int64
			buf []byte
			n   int64
			err error
		}
		free := make(chan []byte, inflight)
		for i := 0; i < inflight; i++ {
			free <- GetBuffer(int(lb))
		}
		chunks := make(chan chunk, inflight)
		go func() {
			defer close(chunks)
			for off := int64(0); off < size; off += lb {
				n := lb
				if off+n > size {
					n = size - off
				}
				var buf []byte
				select {
				case buf = <-free:
				case <-cctx.Done():
					return
				}
				if _, err := io.ReadFull(sf, buf[:n]); err != nil {
					PutBuffer(buf)
					chunks <- chunk{err: err}
					return
				}
				lbIdx := off / lb
				base := lbIdx * perLB * index.HashLen
				for j := int64(0); j < perLB; j++ {
					so := j * sb
					if so >= n {
						break
					}
					sn := sb
					if so+sn > n {
						sn = n - so
					}
					sh := sha256.Sum256(buf[so : so+sn])
					pos := base + j*index.HashLen
					if pos+index.HashLen <= int64(len(nf.SBHashes)) {
						copy(nf.SBHashes[pos:], sh[:])
					}
				}
				chunks <- chunk{off: off, buf: buf, n: n}
			}
		}()

		var writeErr, readErr error
		for ch := range chunks {
			if ch.err != nil {
				if readErr == nil {
					readErr = ch.err
				}
				continue
			}
			if writeErr != nil {
				PutBuffer(ch.buf)
				continue
			}
			if _, err := df.WriteAt(ch.buf[:ch.n], ch.off); err != nil {
				writeErr = err
				cancel()
				PutBuffer(ch.buf)
				continue
			}
			free <- ch.buf
		}
		for {
			select {
			case b := <-free:
				PutBuffer(b)
				continue
			default:
			}
			break
		}
		if writeErr != nil {
			return nil, writeErr
		}
		if readErr != nil {
			return nil, readErr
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

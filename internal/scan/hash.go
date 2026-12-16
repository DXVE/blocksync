// 并行细块哈希与差异区间计算；一次读取按细块求哈希，直接比较细块定位变化。
package scan

import (
	"bytes"
	"context"
	"crypto/sha256"
	"os"
	"runtime"
	"sync"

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
	perLB := lb / sb
	nLB := index.BlockCount(size, lb)
	if nLB == 0 {
		return nil
	}
	if workers < 1 {
		workers = 1
	}
	if int64(workers) > nLB {
		workers = int(nLB)
	}

	var (
		errOnce  sync.Once
		firstErr error
	)
	setErr := func(e error) { errOnce.Do(func() { firstErr = e }) }

	jobs := make(chan int64, workers*2)
	results := make(chan *lbHashes, workers*2)

	var wg sync.WaitGroup
	if workers == 1 && nLB > 1 {
		// 单线程（常见于 USB 盘）用双缓冲流水：一块在算哈希时下一块已经在读
		wg.Add(1)
		go func() {
			defer wg.Done()
			pipelinedWorker(f, size, lb, sb, perLB, jobs, results, setErr)
		}()
	} else {
		// 多线程时各 worker 的读与哈希本身已在核间重叠，每线程只占一块缓冲
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				buf := GetBuffer(int(lb))
				defer PutBuffer(buf)
				failed := false
				for i := range jobs {
					if failed {
						continue // 出错后只排空任务，不再继续无效读取
					}
					off := i * lb
					n := lb
					if off+n > size {
						n = size - off
					}
					if n <= 0 {
						continue
					}
					if _, err := f.ReadAt(buf[:n], off); err != nil {
						setErr(err)
						failed = true
						continue
					}
					results <- hashChunk(buf[:n], sb, perLB, i)
				}
			}()
		}
	}

	go func() {
		for i := int64(0); i < nLB; i++ {
			jobs <- i
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()

	for h := range results {
		fn(h)
	}
	if firstErr != nil {
		return firstErr
	}
	_, err := f.Stat()
	return err
}

// hashChunk 计算一个读取块内各细块的哈希。
func hashChunk(buf []byte, sb, perLB, idx int64) *lbHashes {
	h := &lbHashes{idx: idx, sb: make([]byte, perLB*index.HashLen)}
	n := int64(len(buf))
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
		copy(h.sb[j*index.HashLen:], sh[:])
	}
	return h
}

// pipelinedWorker 是单 worker 的双缓冲读取：读协程预读下一块，本协程同时算上一块哈希。
func pipelinedWorker(f *File, size, lb, sb, perLB int64, jobs <-chan int64, results chan<- *lbHashes, setErr func(error)) {
	const bufCount = 2
	type readChunk struct {
		idx int64
		buf []byte
		n   int64
		err error
	}
	free := make(chan []byte, bufCount)
	for i := 0; i < bufCount; i++ {
		free <- GetBuffer(int(lb))
	}
	chunks := make(chan readChunk, bufCount)
	go func() {
		defer close(chunks)
		failed := false
		for i := range jobs {
			if failed {
				continue // 出错后只排空任务，不再继续无效读取
			}
			off := i * lb
			n := lb
			if off+n > size {
				n = size - off
			}
			if n <= 0 {
				continue
			}
			buf := <-free
			_, err := f.ReadAt(buf[:n], off)
			if err != nil {
				failed = true
			}
			chunks <- readChunk{idx: i, buf: buf, n: n, err: err}
		}
	}()
	for ch := range chunks {
		if ch.err != nil {
			setErr(ch.err)
			free <- ch.buf
			continue
		}
		results <- hashChunk(ch.buf[:ch.n], sb, perLB, ch.idx)
		free <- ch.buf
	}
	for i := 0; i < bufCount; i++ {
		PutBuffer(<-free)
	}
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

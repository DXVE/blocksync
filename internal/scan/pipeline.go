// 分块读取与哈希流水线：读取协程填充缓冲，哈希协程并行计算，结果按分块序号交给消费方。
package scan

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sync"
	"sync/atomic"

	"blocksync/internal/index"
)

// chunkSpec 一段连续读取与哈希范围。
type chunkSpec struct {
	off int64
	n   int64
}

type readChunk struct {
	seq int64
	off int64
	n   int64
	buf []byte
}

type hashedChunk struct {
	seq    int64
	off    int64
	n      int64
	data   []byte
	hashes []byte
}

// readChunkError 记录读取失败的偏移，保留底层错误供调用方识别取消与超时。
type readChunkError struct {
	off int64
	err error
}

func (e *readChunkError) Error() string {
	return fmt.Sprintf("读取偏移 %d 失败: %v", e.off, e.err)
}

func (e *readChunkError) Unwrap() error {
	return e.err
}

// hashInto 对数据按细块顺序求哈希，结果依次写入 out。
func hashInto(data []byte, sb int64, out []byte) []byte {
	need := 0
	for off := int64(0); off < int64(len(data)); {
		n := sb
		if off+n > int64(len(data)) {
			n = int64(len(data)) - off
		}
		sum := sha256.Sum256(data[off : off+n])
		copy(out[need:need+index.HashLen], sum[:])
		need += index.HashLen
		off += n
	}
	return out[:need]
}

// hashPipeline 按分块序号顺序调用 fn；文件读取、哈希与消费使用独立协程和固定缓冲池。
func hashPipeline(ctx context.Context, f *File, specs []chunkSpec, sb int64, workers int, fn func(off, n int64, data, hashes []byte) error) error {
	if len(specs) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = f.ctx
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(specs) == 1 {
		sp := specs[0]
		buf := GetBuffer(int(sp.n))
		defer PutBuffer(buf)
		if _, err := f.ReadAt(buf[:sp.n], sp.off); err != nil {
			return &readChunkError{off: sp.off, err: err}
		}
		hashes := GetBuffer(int((sp.n+sb-1)/sb) * index.HashLen)
		defer PutBuffer(hashes)
		out := hashInto(buf[:sp.n], sb, hashes)
		if err := fn(sp.off, sp.n, buf[:sp.n], out); err != nil {
			return err
		}
		return ctx.Err()
	}
	if workers <= 0 {
		workers = Workers(0)
	}
	if workers > len(specs) {
		workers = len(specs)
	}
	readers := ioConcurrencyFor(f.name, workers)
	if readers > len(specs) {
		readers = len(specs)
	}
	if readers < 1 {
		readers = 1
	}

	var maxN int64 = 1
	for _, sp := range specs {
		if sp.n > maxN {
			maxN = sp.n
		}
	}
	maxHashes := int((maxN+sb-1)/sb) * index.HashLen
	bufCount := readers + workers + 2
	free := make(chan []byte, bufCount)
	for i := 0; i < bufCount; i++ {
		free <- GetBuffer(int(maxN))
	}

	readJobs := make(chan readChunk, readers*2)
	hashJobs := make(chan readChunk, readers*2)
	results := make(chan hashedChunk, bufCount)
	stopCh := make(chan struct{})
	var stopOnce sync.Once
	var failed atomic.Bool
	var firstErr error
	fail := func(err error) {
		stopOnce.Do(func() {
			firstErr = err
			failed.Store(true)
			close(stopCh)
		})
	}

	var producerWG sync.WaitGroup
	producerWG.Add(1)
	go func() {
		defer producerWG.Done()
		for i := range specs {
			if err := ctx.Err(); err != nil {
				close(readJobs)
				fail(err)
				return
			}
			var buf []byte
			select {
			case buf = <-free:
			case <-stopCh:
				close(readJobs)
				return
			}
			sp := specs[i]
			select {
			case readJobs <- readChunk{seq: int64(i), off: sp.off, n: sp.n, buf: buf}:
			case <-stopCh:
				free <- buf
				close(readJobs)
				return
			}
		}
		close(readJobs)
	}()

	var readersWG sync.WaitGroup
	for r := 0; r < readers; r++ {
		readersWG.Add(1)
		go func() {
			defer readersWG.Done()
			for {
				var job readChunk
				select {
				case <-stopCh:
					return
				case j, ok := <-readJobs:
					if !ok {
						return
					}
					job = j
				}
				if err := ctx.Err(); err != nil {
					free <- job.buf
					fail(err)
					return
				}
				if _, err := f.ReadAt(job.buf[:job.n], job.off); err != nil {
					free <- job.buf
					fail(&readChunkError{off: job.off, err: err})
					return
				}
				select {
				case hashJobs <- job:
				case <-stopCh:
					free <- job.buf
					return
				}
			}
		}()
	}

	var hashWG sync.WaitGroup
	for h := 0; h < workers; h++ {
		hashWG.Add(1)
		go func() {
			defer hashWG.Done()
			scratch := GetBuffer(maxHashes)
			defer PutBuffer(scratch)
			for {
				var job readChunk
				select {
				case <-stopCh:
					return
				case j, ok := <-hashJobs:
					if !ok {
						return
					}
					job = j
				}
				if err := ctx.Err(); err != nil {
					free <- job.buf
					fail(err)
					return
				}
				out := hashInto(job.buf[:job.n], sb, scratch)
				hashes := make([]byte, len(out))
				copy(hashes, out)
				select {
				case results <- hashedChunk{seq: job.seq, off: job.off, n: job.n, data: job.buf[:job.n], hashes: hashes}:
				case <-stopCh:
					free <- job.buf
					return
				}
			}
		}()
	}

	go func() {
		readersWG.Wait()
		close(hashJobs)
		producerWG.Wait()
		hashWG.Wait()
		close(results)
	}()

	release := func(c hashedChunk) {
		if c.data != nil {
			free <- c.data[:cap(c.data)]
		}
	}

	pending := make(map[int64]hashedChunk)
	next := int64(0)
	for c := range results {
		if failed.Load() {
			release(c)
			continue
		}
		pending[c.seq] = c
		for {
			ready, ok := pending[next]
			if !ok {
				break
			}
			delete(pending, next)
			if failed.Load() {
				release(ready)
			} else if err := fn(ready.off, ready.n, ready.data, ready.hashes); err != nil {
				fail(err)
				release(ready)
			} else {
				release(ready)
			}
			next++
		}
	}
	for _, c := range pending {
		release(c)
	}
	for job := range readJobs {
		PutBuffer(job.buf[:cap(job.buf)])
	}
	for job := range hashJobs {
		PutBuffer(job.buf[:cap(job.buf)])
	}
	for {
		select {
		case b := <-free:
			PutBuffer(b[:cap(b)])
			continue
		default:
		}
		break
	}
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

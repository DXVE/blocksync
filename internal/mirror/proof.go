// 带变更凭据的扫描：读取前后凭据不一致时中止，返回可用于持久化证明的凭据。
package mirror

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"blocksync/internal/scan"
)

var errChangedDuringScan = errors.New("文件在扫描期间被改动，请重新执行")

// scanStamped 扫描单个文件并校验读取前后变更凭据一致；凭据不可用时返回无效凭据。
func scanStamped(ctx context.Context, path string, lb, sb int64, workers int) (*scan.Result, scan.ChangeStamp, error) {
	before := scan.QueryChangeStamp(ctx, path)
	res, err := scan.ScanFull(ctx, path, lb, sb, workers)
	if err != nil {
		return nil, scan.ChangeStamp{}, err
	}
	after := scan.QueryChangeStamp(ctx, path)
	stamp := scan.ChangeStamp{}
	if before.Valid && after.Valid {
		if !before.Equal(after) {
			return nil, scan.ChangeStamp{}, errChangedDuringScan
		}
		stamp = after
	}
	return res, stamp, nil
}

// scanPairStamped 并发扫描源与目标，各自校验读取期间未变化并返回凭据。
func scanPairStamped(ctx context.Context, rel, absSrc, absDst string, lb, sb int64, wSrc, wDst int) (srcRes, dstRes *scan.Result, srcStamp, dstStamp scan.ChangeStamp, err error) {
	if wSrc == wDst && wSrc > 1 {
		first := (wSrc + 1) / 2
		wSrc, wDst = first, wSrc-first
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg       sync.WaitGroup
		once     sync.Once
		firstErr error
	)
	fail := func(e error) {
		once.Do(func() {
			firstErr = e
			cancel()
		})
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		r, st, e := scanStamped(cctx, absDst, lb, sb, wDst)
		if e != nil {
			fail(fmt.Errorf("读取目标文件 %s 失败: %w", rel, e))
			return
		}
		dstRes = r
		dstStamp = st
	}()
	go func() {
		defer wg.Done()
		r, st, e := scanStamped(cctx, absSrc, lb, sb, wSrc)
		if e != nil {
			fail(fmt.Errorf("比对 %s 失败: %w", rel, e))
			return
		}
		srcRes = r
		srcStamp = st
	}()
	wg.Wait()
	if firstErr != nil {
		return nil, nil, scan.ChangeStamp{}, scan.ChangeStamp{}, firstErr
	}
	return srcRes, dstRes, srcStamp, dstStamp, nil
}

// sourceStampMatches 判断源文件当前凭据是否仍与扫描或已存证明时一致；凭据不可用时跳过比对。
func sourceStampMatches(ctx context.Context, path string, want scan.ChangeStamp) bool {
	if !want.Valid {
		return true
	}
	cur := scan.QueryChangeStamp(ctx, path)
	return cur.Valid && cur.Equal(want)
}

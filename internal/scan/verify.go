// 写后区间校验：按源索引逐细块复读目标文件中实际写入的区间。
package scan

import (
	"bytes"
	"errors"
	"fmt"

	"blocksync/internal/index"
)

// VerifyRanges 复读目标句柄中给定区间的字节，并逐细块与源索引比较。
// 区间按细块对齐；返回实际读取的字节数。任何不一致都返回错误。
func (f *File) VerifyRanges(src *index.File, ranges []Range, workers int) (uint64, error) {
	if src == nil {
		return 0, fmt.Errorf("校验缺少源索引")
	}
	sb := int64(src.SB)
	size := int64(src.Size)
	nSB := src.NSB()
	chunk := int64(4 << 20)
	if chunk < sb {
		chunk = sb
	} else {
		chunk = (chunk / sb) * sb
	}
	var specs []chunkSpec
	for _, r := range ranges {
		end := r.Off + r.Len
		for pos := r.Off; pos < end; {
			want := uint64(chunk)
			if want > end-pos {
				want = end - pos
			}
			specs = append(specs, chunkSpec{off: int64(pos), n: int64(want)})
			pos += want
		}
	}

	var scanned uint64
	err := hashPipeline(f.ctx, f, specs, sb, workers, func(off, n int64, _ []byte, hashes []byte) error {
		scanned += uint64(n)
		local := int64(0)
		for j := int64(0); local < n; j++ {
			pos := off + local
			idx := pos / sb
			if idx >= nSB {
				return fmt.Errorf("写入区间越界：偏移 %d", pos)
			}
			blockLen := int64(sb)
			if rest := size - idx*sb; rest < blockLen {
				blockLen = rest
			}
			if rem := n - local; rem < blockLen {
				blockLen = rem
			}
			if pos%sb != 0 {
				return fmt.Errorf("写入区间未按细块对齐：偏移 %d", pos)
			}
			hpos := j * index.HashLen
			if hpos+index.HashLen > int64(len(hashes)) ||
				!bytes.Equal(hashes[hpos:hpos+index.HashLen], src.SBHash(idx)) {
				return fmt.Errorf("写入后内容校验不一致：偏移 %d 长度 %d", pos, blockLen)
			}
			local += blockLen
		}
		return nil
	})
	if err != nil {
		var re *readChunkError
		if errors.As(err, &re) {
			return scanned, fmt.Errorf("读取目标偏移 %d 校验失败: %w", re.off, re.err)
		}
		return scanned, err
	}
	return scanned, nil
}

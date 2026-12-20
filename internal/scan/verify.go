// 写后区间校验：按源索引逐细块复读目标文件中实际写入的区间。
package scan

import (
	"bytes"
	"crypto/sha256"
	"fmt"

	"blocksync/internal/index"
)

// VerifyRanges 复读目标句柄中给定区间的字节，并逐细块与源索引比较。
// 区间按细块对齐；返回实际读取的字节数。任何不一致都返回错误。
func (f *File) VerifyRanges(src *index.File, ranges []Range) (uint64, error) {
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
	buf := GetBuffer(int(chunk))
	defer PutBuffer(buf)
	var scanned uint64
	for _, r := range ranges {
		end := r.Off + r.Len
		for pos := r.Off; pos < end; {
			want := uint64(chunk)
			if want > end-pos {
				want = end - pos
			}
			if _, err := f.ReadAt(buf[:want], int64(pos)); err != nil {
				return scanned, fmt.Errorf("读取目标偏移 %d 校验失败: %w", pos, err)
			}
			scanned += want
			local := uint64(0)
			for local < want {
				off := int64(pos + local)
				idx := off / sb
				if idx >= nSB {
					return scanned, fmt.Errorf("写入区间越界：偏移 %d", off)
				}
				blockLen := int64(sb)
				if rest := size - idx*sb; rest < blockLen {
					blockLen = rest
				}
				if rem := int64(want - local); rem < blockLen {
					blockLen = rem
				}
				if off%sb != 0 {
					return scanned, fmt.Errorf("写入区间未按细块对齐：偏移 %d", off)
				}
				h := sha256.Sum256(buf[local : local+uint64(blockLen)])
				if !bytes.Equal(h[:], src.SBHash(idx)) {
					return scanned, fmt.Errorf("写入后内容校验不一致：偏移 %d 长度 %d", off, blockLen)
				}
				local += uint64(blockLen)
			}
			pos += want
		}
	}
	return scanned, nil
}

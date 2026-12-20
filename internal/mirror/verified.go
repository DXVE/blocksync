// 已验证状态：记录两侧文件上次同步并校验时的变更凭据与目标索引摘要，
// 作为本轮跳过读取或复用目标索引的证明；任何字段不符都按无证明处理。
package mirror

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"blocksync/internal/index"
	"blocksync/internal/scan"
)

const (
	verifiedMagic   = "BLKVER1\x00"
	verifiedVersion = uint32(1)
	verifiedExt     = ".ver"
	// magic(8) + version(4) + LB(4) + SB(4) + digest(32) + 两侧凭据各 40
	verifiedSize = 8 + 4 + 4 + 4 + 32 + 2*40
)

// verifiedState 一个文件上次成功同步并校验后的状态。
type verifiedState struct {
	LB, SB   uint32
	Digest   [index.HashLen]byte
	Src, Dst scan.ChangeStamp
}

type verifiedStore struct {
	root string
}

func newVerifiedStore(stateDir string) *verifiedStore {
	return &verifiedStore{root: filepath.Join(stateDir, "verified")}
}

func (s *verifiedStore) target(rel string) string {
	return filepath.Join(s.root, filepath.FromSlash(rel)) + verifiedExt
}

func (s *verifiedStore) Load(rel string) (*verifiedState, error) {
	b, err := os.ReadFile(s.target(rel))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(b) != verifiedSize || string(b[:8]) != verifiedMagic {
		return nil, fmt.Errorf("已验证状态损坏: %s", rel)
	}
	if ver := binary.LittleEndian.Uint32(b[8:12]); ver != verifiedVersion {
		return nil, fmt.Errorf("不支持的已验证状态版本 %d", ver)
	}
	v := &verifiedState{
		LB: binary.LittleEndian.Uint32(b[12:16]),
		SB: binary.LittleEndian.Uint32(b[16:20]),
	}
	copy(v.Digest[:], b[20:52])
	off := 52
	readStamp := func() scan.ChangeStamp {
		st := scan.ChangeStamp{
			Valid:        true,
			VolumeSerial: binary.LittleEndian.Uint64(b[off:]),
			FileID:       binary.LittleEndian.Uint64(b[off+8:]),
			USN:          binary.LittleEndian.Uint64(b[off+16:]),
			Size:         binary.LittleEndian.Uint64(b[off+24:]),
			MtimeNano:    int64(binary.LittleEndian.Uint64(b[off+32:])),
		}
		off += 40
		return st
	}
	v.Src = readStamp()
	v.Dst = readStamp()
	return v, nil
}

func (s *verifiedStore) Save(rel string, v *verifiedState) error {
	if v == nil {
		return errors.New("已验证状态为空")
	}
	b := make([]byte, verifiedSize)
	copy(b[:8], verifiedMagic)
	binary.LittleEndian.PutUint32(b[8:], verifiedVersion)
	binary.LittleEndian.PutUint32(b[12:], v.LB)
	binary.LittleEndian.PutUint32(b[16:], v.SB)
	copy(b[20:52], v.Digest[:])
	off := 52
	writeStamp := func(st scan.ChangeStamp) {
		binary.LittleEndian.PutUint64(b[off:], st.VolumeSerial)
		binary.LittleEndian.PutUint64(b[off+8:], st.FileID)
		binary.LittleEndian.PutUint64(b[off+16:], st.USN)
		binary.LittleEndian.PutUint64(b[off+24:], st.Size)
		binary.LittleEndian.PutUint64(b[off+32:], uint64(st.MtimeNano))
		off += 40
	}
	writeStamp(v.Src)
	writeStamp(v.Dst)
	p := s.target(rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (s *verifiedStore) Delete(rel string) error {
	err := os.Remove(s.target(rel))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *verifiedStore) List() ([]string, error) {
	var out []string
	if _, err := os.Stat(s.root); errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	err := filepath.Walk(s.root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(info.Name(), verifiedExt) {
			return nil
		}
		rel, err := filepath.Rel(s.root, p)
		if err != nil {
			return err
		}
		out = append(out, strings.TrimSuffix(filepath.ToSlash(rel), verifiedExt))
		return nil
	})
	return out, err
}

// sealOK 判断状态与目标索引、块参数及摘要是否绑定一致。
func (v *verifiedState) sealOK(idx *index.File, lb, sb int64) bool {
	if v == nil || idx == nil {
		return false
	}
	if v.LB != uint32(lb) || v.SB != uint32(sb) || idx.LB != uint32(lb) || idx.SB != uint32(sb) {
		return false
	}
	return idx.ContentDigest() == v.Digest
}

// srcProof 判断源侧自上次校验后未变，且已存索引可作为当前源内容的依据。
func (v *verifiedState) srcProof(idx *index.File, stamp scan.ChangeStamp, lb, sb int64) bool {
	if !stamp.Valid || !stamp.Equal(v.Src) || !v.sealOK(idx, lb, sb) {
		return false
	}
	return uint64(idx.Size) == stamp.Size
}

// dstProof 判断目标侧自上次校验后未变，且已存索引可作为当前目标内容的依据。
func (v *verifiedState) dstProof(idx *index.File, stamp scan.ChangeStamp, lb, sb int64) bool {
	if !stamp.Valid || !stamp.Equal(v.Dst) || !v.sealOK(idx, lb, sb) {
		return false
	}
	return uint64(idx.Size) == stamp.Size
}

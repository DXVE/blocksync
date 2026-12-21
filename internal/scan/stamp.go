// 文件变更凭据：文件系统记录的卷序列号、文件标识、更新序列号与元数据，
// 用于证明文件自上次校验后未被改动；仅作跳过读盘与复用索引的依据。
package scan

// ChangeStamp 一个文件在某时刻的变更凭据；Valid 为假表示当前平台或文件系统不提供该凭据。
type ChangeStamp struct {
	Valid        bool
	VolumeSerial uint64
	FileID       uint64
	USN          uint64
	Size         uint64
	MtimeNano    int64
	// CtimeNano 是 NTFS 的 ChangeTime（任何内容或元数据改动都会推进），
	// 只用于关闭句柄后确认期间没有外部改动，不参与跨轮持久化与 Equal 比较。
	CtimeNano int64
}

// Equal 判断两份凭据是否指向同一文件且内容与元数据都未变化。
func (s ChangeStamp) Equal(o ChangeStamp) bool {
	return s.VolumeSerial == o.VolumeSerial &&
		s.FileID == o.FileID &&
		s.USN == o.USN &&
		s.Size == o.Size &&
		s.MtimeNano == o.MtimeNano
}

// SameFile 判断两份凭据是否仍指向同一个文件对象（卷与文件标识相同）。
func (s ChangeStamp) SameFile(o ChangeStamp) bool {
	return s.VolumeSerial == o.VolumeSerial && s.FileID == o.FileID
}

// SealedAfterClose 判断关闭句柄后的凭据 after 是否仍代表关闭前 before 指向的已校验内容：
// 同一文件、长度、修改时间与 ChangeTime 均未变，且 USN 不回落。
// 关闭句柄会追加一条关闭记录并推进 USN，其他文件写入也会在日志里留下间隔，
// 因此不比较 USN 增量大小；内容或元数据的任何外部改动都会改变 ChangeTime 或 USN 方向。
func SealedAfterClose(before, after ChangeStamp) bool {
	if !before.Valid || !after.Valid || !after.SameFile(before) {
		return false
	}
	if after.Size != before.Size || after.MtimeNano != before.MtimeNano || after.CtimeNano != before.CtimeNano {
		return false
	}
	return after.USN >= before.USN
}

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

// 状态目录；索引与回收站按文件存放在该目录下，不进入同步范围。
package state

import (
	"path/filepath"
)

const StateDirName = ".blocksync"

// Dir 返回目录下的状态子目录。索引与回收站都放在这里，不进入同步范围。
func Dir(local string) string {
	return filepath.Join(local, StateDirName)
}

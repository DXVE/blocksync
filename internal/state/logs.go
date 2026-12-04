// 本机日志文件的位置与过期清理：命令行与图形界面共用同一目录，文件名前缀区分来源。
package state

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	logKeepDays   = 7         // 日志文件保留天数
	logTotalLimit = 200 << 20 // 日志目录总大小上限
)

// logPrefixes 是本程序写出的日志文件名前缀，清理只处理这些文件。
var logPrefixes = []string{"gui-", "cli-"}

// NewLogPath 清理过期日志并返回本次运行的日志文件路径；prefix 取 gui 或 cli。
// 文件由调用方创建：命令行自行打开，图形界面把路径交给子进程写入。
func NewLogPath(prefix string, now time.Time) (string, error) {
	dir, err := LogsDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	pruneLogs(dir, now)
	name := prefix + "-" + now.Format("20060102-150405") + "-" + strconv.Itoa(os.Getpid()) + ".log"
	return filepath.Join(dir, name), nil
}

// pruneLogs 删除超过保留期或超出总量上限的旧日志，只处理本程序生成的文件。
func pruneLogs(dir string, now time.Time) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type item struct {
		path string
		mod  time.Time
		size int64
	}
	var items []item
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".log") || !hasLogPrefix(name) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		items = append(items, item{filepath.Join(dir, name), info.ModTime(), info.Size()})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].mod.After(items[j].mod) })
	var total int64
	for _, it := range items {
		total += it.size
		if now.Sub(it.mod) > logKeepDays*24*time.Hour || total > logTotalLimit {
			if os.Remove(it.path) == nil {
				total -= it.size
			}
		}
	}
}

// hasLogPrefix 判断文件名是否属于本程序写出的一类日志。
func hasLogPrefix(name string) bool {
	for _, p := range logPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

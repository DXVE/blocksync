package state

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 日志路径落在本机日志目录，按前缀与时间命名；过期文件在建立路径时清理。
func TestNewLogPathPrunesStale(t *testing.T) {
	base := t.TempDir()
	t.Setenv("LOCALAPPDATA", base)

	logDir := filepath.Join(base, "blocksync", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := []string{
		filepath.Join(logDir, "gui-20200101-000000-1.log"),
		filepath.Join(logDir, "cli-20200101-000000-2.log"),
	}
	keep := filepath.Join(logDir, "other-20200101-000000-3.log")
	old := time.Now().Add(-30 * 24 * time.Hour)
	for _, p := range append(stale, keep) {
		if err := os.WriteFile(p, []byte("旧内容"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}

	p, err := NewLogPath("cli", time.Now())
	if err != nil {
		t.Fatalf("应能算出日志路径: %v", err)
	}
	if filepath.Dir(p) != logDir || !strings.HasPrefix(filepath.Base(p), "cli-") || !strings.HasSuffix(p, ".log") {
		t.Fatalf("日志路径不符合预期: %s", p)
	}
	for _, s := range stale {
		if _, err := os.Stat(s); !os.IsNotExist(err) {
			t.Fatalf("过期日志应被清理: %s", s)
		}
	}
	// 不认识的命名不动，避免误删其它程序的日志
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("非本程序日志不应被清理: %v", err)
	}
}

// 总量超过上限时也从最旧的开始删除。
func TestNewLogPathPrunesOverLimit(t *testing.T) {
	base := t.TempDir()
	t.Setenv("LOCALAPPDATA", base)

	logDir := filepath.Join(base, "blocksync", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 120<<20)
	names := []string{"gui-20260101-000000-1.log", "cli-20260101-000000-2.log"}
	for i, n := range names {
		p := filepath.Join(logDir, n)
		if err := os.WriteFile(p, big, 0o644); err != nil {
			t.Fatal(err)
		}
		mod := time.Now().Add(-time.Duration(len(names)-i) * time.Hour)
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := NewLogPath("gui", time.Now()); err != nil {
		t.Fatal(err)
	}
	// 两份 120 MB 已超上限，最旧的一份必须被删除
	if _, err := os.Stat(filepath.Join(logDir, names[0])); !os.IsNotExist(err) {
		t.Fatal("超出总量上限时最旧的日志应被清理")
	}
}

//go:build windows

package mirror

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"blocksync/internal/scan"
)

// 计划摘要与真正的配对逻辑使用同一个比较键：仅大小写不同应算比对或大小变化，不算新增。
func TestPlanUsesCaseInsensitivePairing(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "Readme.txt"), []byte("new-content"))
	write(t, filepath.Join(dst, "readme.txt"), []byte("old-content"))

	srcFiles, _, err := scan.WalkStats(context.Background(), src, scan.DefaultExcludes)
	if err != nil {
		t.Fatal(err)
	}
	dstFiles, err := scan.Walk(context.Background(), dst, scan.DefaultExcludes)
	if err != nil {
		t.Fatal(err)
	}
	dstMap := map[string]scan.Entry{}
	for _, f := range dstFiles {
		dstMap[scan.PathKey(f.Rel)] = f
	}
	got := buildPlan(Options{Source: src, Target: dst}, srcFiles, dstMap, nil)
	if got.NewFiles != 0 || got.CompareFiles != 1 {
		t.Fatalf("大小写不同的同名文件应算比对：NewFiles=%d Resized=%d Compare=%d",
			got.NewFiles, got.ResizedFiles, got.CompareFiles)
	}
}

func TestCaseOnlyNameIsNotDeleted(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "Readme.txt"), []byte("source"))
	write(t, filepath.Join(dst, "readme.txt"), []byte("old"))

	if rep := run(t, src, dst, false); rep.FilesChanged != 1 {
		t.Fatalf("应更新 1 个文件，实际 %d", rep.FilesChanged)
	}
	entries, err := os.ReadDir(dst)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if e.Name() != ".blocksync" {
			names = append(names, e.Name())
		}
	}
	if len(names) != 1 {
		t.Fatalf("目标应只保留一个文件，实际 %v", names)
	}
	if got, err := os.ReadFile(filepath.Join(dst, names[0])); err != nil || string(got) != "source" {
		t.Fatalf("目标内容不正确: err=%v 内容=%q", err, got)
	}
	if rep := run(t, src, dst, false); rep.FilesChanged != 0 {
		t.Fatalf("第二次同步不应再有改动，实际 %d", rep.FilesChanged)
	}
}

func TestCaseOnlyNameSameContent(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "Readme.txt"), []byte("same"))
	write(t, filepath.Join(dst, "readme.txt"), []byte("same"))

	if rep := run(t, src, dst, false); rep.FilesChanged != 0 {
		t.Fatalf("内容一致时不应改动，实际 %d", rep.FilesChanged)
	}
	entries, err := os.ReadDir(dst)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if e.Name() != ".blocksync" {
			names = append(names, e.Name())
		}
	}
	if len(names) != 1 {
		t.Fatalf("目标应只保留一个文件，实际 %v", names)
	}
	// 源端每轮都会整份读取并重算哈希，读取量非零；关键是没有改动。
	if rep := run(t, src, dst, false); rep.FilesChanged != 0 || rep.BytesWritten != 0 {
		t.Fatalf("重建索引后应恢复为空操作，实际改动 %d、写入 %d", rep.FilesChanged, rep.BytesWritten)
	}
}

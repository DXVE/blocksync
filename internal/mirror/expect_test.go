package mirror

import (
	"strings"
	"testing"
)

// 参数方向与期望方向首尾对调时必须拒绝，且不产生任何写入。
func TestRunRejectsReversedExpectDirection(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	_, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB, DryRun: true,
		ExpectSrc: dst, ExpectDst: src,
	})
	if err == nil {
		t.Fatal("方向相反时本应拒绝")
	}
	if !strings.Contains(err.Error(), "方向与配置方向不一致") {
		t.Fatalf("错误信息不含方向说明: %v", err)
	}
}

// 期望方向与参数一致时照常执行。
func TestRunAcceptsSameExpectDirection(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	if _, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB, DryRun: true,
		ExpectSrc: src, ExpectDst: dst,
	}); err != nil {
		t.Fatalf("方向一致时不应报错: %v", err)
	}
}

// 期望方向只给一侧时拒绝，避免退化成"校验了个空"。
func TestRunRejectsPartialExpectDirection(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	if _, err := Run(Options{
		Source: src, Target: dst, LB: tLB, SB: tSB, DryRun: true,
		ExpectSrc: src,
	}); err == nil {
		t.Fatal("只给一侧期望方向时本应拒绝")
	}
}

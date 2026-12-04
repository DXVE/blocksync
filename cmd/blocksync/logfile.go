package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"blocksync/internal/version"
)

// logDetail 是日志文件的写入句柄，供只应落盘、不上屏的内容使用；没有日志文件时为 nil。
var logDetail io.Writer

// startLogTee 把本进程的标准输出与标准错误同时写进日志文件。
// merged 为真时表示两者的目标本来就是同一个管道（图形界面），此时合并成一条管道拷贝，
// 保证两路的先后顺序；否则各建一条以保留 stdout/stderr 的区分（重定向语义不变）。
// note 非空时紧跟文件头写一行备注，用于记录图形界面选中的配置名等上下文。
// 返回的收尾函数写入退出码并关闭文件；path 为空时返回 (nil, nil)。
func startLogTee(path, note string, merged bool) (stop func(code int), err error) {
	if path == "" {
		return nil, nil
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	// 头部直接写文件：此时标准输出尚未被接管
	fmt.Fprintf(f, "===== %s  blocksync %s  %s =====\n",
		time.Now().Format("2006-01-02 15:04:05"), version.Version, strings.Join(os.Args[1:], " "))
	if note != "" {
		fmt.Fprintf(f, "%s\n", note)
	}

	locked := &lockedWriter{w: f}
	oldOut, oldErr := os.Stdout, os.Stderr

	if merged {
		r, w, err := os.Pipe()
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		os.Stdout, os.Stderr = w, w
		logDetail = locked
		var wg sync.WaitGroup
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = io.Copy(io.MultiWriter(oldOut, locked), r) }()
		return func(code int) {
			_ = w.Close()
			wg.Wait()
			fmt.Fprintf(f, "===== 结束：退出码 %d =====\n", code)
			logDetail = nil
			_ = f.Close()
		}, nil
	}

	outR, outW, err := os.Pipe()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		_ = f.Close()
		return nil, err
	}
	os.Stdout, os.Stderr = outW, errW
	logDetail = locked

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = io.Copy(io.MultiWriter(oldOut, locked), outR) }()
	go func() { defer wg.Done(); _, _ = io.Copy(io.MultiWriter(oldErr, locked), errR) }()

	return func(code int) {
		// 先让两路排空，再写收尾与关闭，避免尾部内容落在文件之外
		_ = outW.Close()
		_ = errW.Close()
		wg.Wait()
		fmt.Fprintf(f, "===== 结束：退出码 %d =====\n", code)
		logDetail = nil
		_ = f.Close()
	}, nil
}

// lockedWriter 串行化两路输出对同一文件的写入，避免两次写入交错。
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// Package wal 在内存索引之前追加 append-only 日志，使持久化状态成为事实来源。
// 进程重启时重放 WAL 即可恢复 TaskRun、TaskEvent、审批与幂等去重状态。
package wal

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/store"
	"lui-for-all/backend/internal/store/memory"
)

// WAL 是生产环境使用的存储引擎：WAL 文件是事实来源，内存只是索引投影。
type WAL struct {
	*memory.Memory
	mu     sync.Mutex
	file   *os.File
	path   string
	broken error
}

// Open 打开或创建 WAL，并从头重放所有命令恢复状态。
func Open(path string) (*WAL, error) {
	if path == "" {
		return nil, fmt.Errorf("WAL 路径不能为空")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("创建 WAL 目录失败: %w", err)
	}
	inner := memory.New()
	if _, err := os.Stat(path); err == nil {
		rf, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rf.Close() }()
		scanner := bufio.NewScanner(rf)
		scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
		line := 0
		for scanner.Scan() {
			line++
			raw := scanner.Bytes()
			if len(raw) == 0 {
				continue
			}
			var c store.Command
			if err := contract.Unmarshal(raw, &c); err != nil {
				return nil, fmt.Errorf("WAL 第 %d 行损坏: %w", line, err)
			}
			if _, err := inner.Apply(context.Background(), c); err != nil {
				return nil, fmt.Errorf("WAL 第 %d 行重放失败: %w", line, err)
			}
		}
		if err := scanner.Err(); err != nil {
			return nil, fmt.Errorf("读取 WAL 失败: %w", err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("打开 WAL 失败: %w", err)
	}
	return &WAL{Memory: inner, file: f, path: path}, nil
}

// Apply 先更新内存索引得到最终命令（含事件序号、幂等状态），再把最终命令落盘并 fsync。
// 落盘失败时引擎立即进入不可用状态并拒绝后续写入，避免内存与磁盘静默不一致。
func (w *WAL) Apply(ctx context.Context, c store.Command) (store.Command, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.broken != nil {
		return c, fmt.Errorf("WAL 引擎已因持久化失败停止服务: %w", w.broken)
	}
	final, err := w.Memory.Apply(ctx, c)
	if err != nil {
		return final, err
	}
	raw, err := contract.Marshal(final)
	if err != nil {
		return final, err
	}
	if _, err := w.file.Write(append(raw, '\n')); err != nil {
		w.broken = err
		return final, fmt.Errorf("写入 WAL 失败: %w", err)
	}
	if err := w.file.Sync(); err != nil {
		w.broken = err
		return final, fmt.Errorf("同步 WAL 失败: %w", err)
	}
	return final, nil
}

// Close 关闭 WAL 文件。
func (w *WAL) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	return w.file.Close()
}

// Path 返回 WAL 文件路径，便于运维与备份。
func (w *WAL) Path() string { return w.path }

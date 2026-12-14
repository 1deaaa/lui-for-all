package agent

import (
	"context"
	"sync"

	"lui-for-all/backend/internal/store"
)

// checkPointStore 是 Eino 检查点的持久化实现。
//
// 生产环境把检查点写进 WAL（进程重启后可继续被中断的图），
// 未注入存储时退回进程内实现，仅用于单元测试。
// 检查点不是业务事实来源：TaskRun / TaskEvent 仍然是唯一审计口径（AGENTS.md 2.4）。
type checkPointStore struct {
	mu   sync.RWMutex
	mem  map[string][]byte
	repo *store.Facade
}

func newCheckPointStore(repo *store.Facade) *checkPointStore {
	return &checkPointStore{mem: map[string][]byte{}, repo: repo}
}

// Get 读取检查点。
func (c *checkPointStore) Get(ctx context.Context, id string) ([]byte, bool, error) {
	if c.repo != nil {
		return c.repo.GetCheckpoint(ctx, id)
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	raw, ok := c.mem[id]
	if !ok {
		return nil, false, nil
	}
	return append([]byte(nil), raw...), true, nil
}

// Set 写入检查点。
func (c *checkPointStore) Set(ctx context.Context, id string, raw []byte) error {
	if c.repo != nil {
		return c.repo.PutCheckpoint(ctx, id, raw)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mem[id] = append([]byte(nil), raw...)
	return nil
}

// Delete 实现可选的 CheckPointDeleter，任务进入终态后清理检查点。
func (c *checkPointStore) Delete(ctx context.Context, id string) error {
	if c.repo != nil {
		return c.repo.DeleteCheckpoint(ctx, id)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.mem, id)
	return nil
}

// 中断点与审批单的映射键前缀：恢复时必须知道要 resume 哪些中断 ID。
const interruptMapPrefix = "interrupts:"

// saveInterruptMap 持久化「中断 ID → 审批单 ID」映射。
func (c *checkPointStore) saveInterruptMap(ctx context.Context, taskRunID string, mapping map[string]string) error {
	raw, err := encodeInterruptMap(mapping)
	if err != nil {
		return err
	}
	return c.Set(ctx, interruptMapPrefix+taskRunID, raw)
}

// loadInterruptMap 读取映射；不存在时返回空表（首次运行或已清理）。
func (c *checkPointStore) loadInterruptMap(ctx context.Context, taskRunID string) map[string]string {
	raw, ok, err := c.Get(ctx, interruptMapPrefix+taskRunID)
	if err != nil || !ok {
		return map[string]string{}
	}
	return decodeInterruptMap(raw)
}

// dropInterruptMap 清理映射。
func (c *checkPointStore) dropInterruptMap(ctx context.Context, taskRunID string) {
	_ = c.Delete(ctx, interruptMapPrefix+taskRunID)
}

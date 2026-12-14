package httpserver

import "sync"

// progressSnapshot 是某个项目最近一次上报的发现阶段。
type progressSnapshot struct {
	step    int
	message string
}

// ProgressTracker 按项目 ID 保存发现阶段的实时进度。
// 注册表是可注入的：主代理通过 SetProgressTracker 换成自建实例后，
// build 层更细的阶段回调与 projectsDiscover 上报会落到同一份状态里，
// projectsStatus 只依赖本注册表即可读到最新阶段。
type ProgressTracker struct {
	mu      sync.RWMutex
	records map[string]progressSnapshot
}

// NewProgressTracker 创建空的进度注册表。
func NewProgressTracker() *ProgressTracker {
	return &ProgressTracker{records: make(map[string]progressSnapshot)}
}

// Register 记录项目的最新阶段。step 规范到 0~100，
// 保证 /status 返回的 progress 始终是合法百分比。
func (p *ProgressTracker) Register(projectID string, step int, message string) {
	if projectID == "" {
		return
	}
	if step < 0 {
		step = 0
	}
	if step > 100 {
		step = 100
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.records == nil {
		p.records = make(map[string]progressSnapshot)
	}
	p.records[projectID] = progressSnapshot{step: step, message: message}
}

// Snapshot 读取项目的最新阶段，第三个返回值表示是否存在记录。
func (p *ProgressTracker) Snapshot(projectID string) (int, string, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	snap, ok := p.records[projectID]
	return snap.step, snap.message, ok
}

var (
	progressMu      sync.RWMutex
	progressTracker = NewProgressTracker()
)

// SetProgressTracker 注入当前进程使用的进度注册表；传入 nil 时换回全新实例。
func SetProgressTracker(t *ProgressTracker) {
	if t == nil {
		t = NewProgressTracker()
	}
	progressMu.Lock()
	defer progressMu.Unlock()
	progressTracker = t
}

// RegisterProgress 向当前生效的注册表上报发现阶段。
// 主代理把 build 层的阶段回调接进来时直接调用本函数即可。
func RegisterProgress(projectID string, step int, message string) {
	progressMu.RLock()
	t := progressTracker
	progressMu.RUnlock()
	t.Register(projectID, step, message)
}

// ProgressOf 读取当前生效注册表中项目的发现阶段。
func ProgressOf(projectID string) (int, string, bool) {
	progressMu.RLock()
	t := progressTracker
	progressMu.RUnlock()
	return t.Snapshot(projectID)
}

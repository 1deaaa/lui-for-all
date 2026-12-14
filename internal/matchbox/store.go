package matchbox

import (
	jsonv1 "encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// Store 是配置域的持久化抽象。默认实现 FileStore 用「单快照 + 原子替换」；
// 替换为 SQL 引擎只需实现本接口，Manager 无需改动。
type Store interface {
	Load() (Snapshot, error)
	Save(Snapshot) error
	ReloadIfChanged() (Snapshot, bool, error)
	Dir() string
}

// Paths 复刻 Python 版 paths.py 的磁盘布局，AGENT_MATCHBOX_HOME 优先。
type Paths struct {
	Home      string
	Snapshot  string
	CfgYAML   string
	KeyYAML   string
	EnvFile   string
	StateFile string
}

// ResolvePaths 计算全部路径；home 为空时回退到工作目录下的 agent_matchbox。
func ResolvePaths(home string) Paths {
	if home == "" {
		home = os.Getenv("AGENT_MATCHBOX_HOME")
	}
	if home == "" {
		home = filepath.Join("workspace", "agent_matchbox")
	}
	return Paths{
		Home:      home,
		Snapshot:  filepath.Join(home, "matchbox_snapshot.json"),
		CfgYAML:   filepath.Join(home, "matchbox_cfg.yaml"),
		KeyYAML:   filepath.Join(home, "matchbox_key.yaml"),
		EnvFile:   filepath.Join(home, ".env"),
		StateFile: filepath.Join(home, "matchbox_state.json"),
	}
}

// FileStore 用 Go 1.24 的 os.Root 把全部文件操作限制在 home 目录内，
// 阻断符号链接逃逸（Python 版没有这层防护）。写入走临时文件 + Rename 原子替换。
type FileStore struct {
	mu   sync.Mutex
	dir  string
	file string
	root *os.Root

	lastSize  int64
	lastModNS int64
}

// NewFileStore 打开（必要时创建）配置目录。
func NewFileStore(p Paths) (*FileStore, error) {
	if err := os.MkdirAll(p.Home, 0o700); err != nil {
		return nil, fmt.Errorf("创建 matchbox home 失败: %w", err)
	}
	root, err := os.OpenRoot(p.Home)
	if err != nil {
		return nil, fmt.Errorf("打开配置根目录失败: %w", err)
	}
	return &FileStore{dir: p.Home, file: filepath.Base(p.Snapshot), root: root}, nil
}

// Dir 返回配置根目录。
func (f *FileStore) Dir() string { return f.dir }

// Close 释放 os.Root 句柄。
func (f *FileStore) Close() error {
	if f.root == nil {
		return nil
	}
	err := f.root.Close()
	f.root = nil
	return err
}

// Load 读取快照；文件不存在时返回全新快照。
func (f *FileStore) Load() (Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loadLocked()
}

func (f *FileStore) loadLocked() (Snapshot, error) {
	r, err := f.root.Open(f.file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			f.lastSize, f.lastModNS = 0, 0
			return newSnapshot(), nil
		}
		return Snapshot{}, fmt.Errorf("读取快照失败: %w", err)
	}
	defer func() { _ = r.Close() }()
	st, err := r.Stat()
	if err == nil {
		f.lastSize, f.lastModNS = st.Size(), st.ModTime().UnixNano()
	}
	raw, err := io.ReadAll(r) // Go 1.26 起约 2× 快、中间内存减半
	if err != nil {
		return Snapshot{}, fmt.Errorf("读取快照内容失败: %w", err)
	}
	if len(raw) == 0 {
		return newSnapshot(), nil
	}
	var s Snapshot
	if err := jsonv2UnmarshalCompat(raw, &s); err != nil {
		return Snapshot{}, fmt.Errorf("解析快照失败: %w", err)
	}
	if s.Version == 0 {
		s.Version = 1
	}
	if s.NextID < 1 {
		s.NextID = 1
	}
	return s, nil
}

// jsonv2UnmarshalCompat 对外部可能由旧版本写出的脏 JSON 放宽：
// Go 1.27 的 json/v2 默认拒绝重复键与非法 UTF-8，历史文件需要兼容回放。
func jsonv2UnmarshalCompat(raw []byte, out any) error {
	if err := jsonv2.Unmarshal(raw, out); err == nil {
		return nil
	}
	// 退回 v1 语义（宽松：容忍重复键与非法 UTF-8），再用规范化结果重新灌入目标。
	var generic any
	if err := jsonv1.Unmarshal(raw, &generic); err != nil {
		return err
	}
	clean, err := jsonv1.Marshal(generic)
	if err != nil {
		return err
	}
	return jsonv2.Unmarshal(clean, out)
}

// Save 原子替换整个快照。
func (f *FileStore) Save(s Snapshot) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, err := jsonv2.Marshal(s)
	if err != nil {
		return fmt.Errorf("序列化快照失败: %w", err)
	}
	tmp := f.file + ".tmp"
	if err := f.root.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("写入临时快照失败: %w", err)
	}
	if err := f.root.Rename(tmp, f.file); err != nil {
		_ = f.root.Remove(tmp)
		return fmt.Errorf("替换快照失败: %w", err)
	}
	// Windows 上 Rename 后 Stat 需要重新打开，避免缓存的 mtime 造成误判。
	f.lastSize, f.lastModNS = int64(len(raw)), 0
	return nil
}

// ReloadIfChanged 用 mtime/size 做廉价失效判断（复刻 env_utils 的缓存策略），
// 让 GUI 与 server 同时指向同一 home 时能感知对方的写入。
func (f *FileStore) ReloadIfChanged() (Snapshot, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.root.Open(f.file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if f.lastSize == 0 {
				return Snapshot{}, false, nil
			}
			f.lastSize, f.lastModNS = 0, 0
			return newSnapshot(), true, nil
		}
		return Snapshot{}, false, err
	}
	st, err := r.Stat()
	if err != nil {
		_ = r.Close()
		return Snapshot{}, false, err
	}
	if st.Size() == f.lastSize && (f.lastModNS == 0 || st.ModTime().UnixNano() == f.lastModNS) {
		_ = r.Close()
		return Snapshot{}, false, nil
	}
	_ = r.Close()
	s, err := f.loadLocked()
	if err != nil {
		return Snapshot{}, false, err
	}
	return s, true, nil
}

// ReadText / WriteText 供 YAML / .env 读写复用同一个 os.Root。
func (f *FileStore) ReadText(name string) (string, error) {
	r, err := f.root.Open(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	defer func() { _ = r.Close() }()
	b, err := io.ReadAll(r)
	return string(b), err
}

// WriteText 原子写入文本文件。
func (f *FileStore) WriteText(name, content string, mode os.FileMode) error {
	tmp := name + ".tmp"
	if err := f.root.WriteFile(tmp, []byte(content), mode); err != nil {
		return err
	}
	if err := f.root.Rename(tmp, name); err != nil {
		_ = f.root.Remove(tmp)
		return err
	}
	return nil
}

// Exists 判断 home 内是否存在某文件。
func (f *FileStore) Exists(name string) bool {
	r, err := f.root.Open(name)
	if err != nil {
		return false
	}
	_ = r.Close()
	return true
}

// InMemoryStore 是 Store 的纯内存实现，供测试、GUI 离线预览与「无外部配置」
// 场景使用。它让 Manager 在没有磁盘权限时也能完整工作。
type InMemoryStore struct {
	mu   sync.Mutex
	snap Snapshot
}

// NewInMemoryStore 构造内存存储（可传入初始快照）。
func NewInMemoryStore(initial *Snapshot) *InMemoryStore {
	s := newSnapshot()
	if initial != nil {
		s = *initial
	}
	return &InMemoryStore{snap: s}
}

// Load 返回快照副本。
func (s *InMemoryStore) Load() (Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneSnapshot(s.snap), nil
}

// Save 覆盖快照。
func (s *InMemoryStore) Save(snap Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snap = cloneSnapshot(snap)
	return nil
}

// ReloadIfChanged 内存存储没有外部写入，恒返回未变化。
func (s *InMemoryStore) ReloadIfChanged() (Snapshot, bool, error) {
	return Snapshot{}, false, nil
}

// Dir 返回逻辑目录名。
func (s *InMemoryStore) Dir() string { return "memory://matchbox" }

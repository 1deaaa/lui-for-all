// Package build 是建图阶段：从 OpenAPI、源码语法证据中发现路由与能力，
// 产出可持久化、可追踪、可复现的版本化契约。执行阶段不得依赖本包内部对象。
package build

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"

	"lui-for-all/backend/internal/contract"
)

// ErrNoAdapter 表示没有适配器可以处理该文件。
var ErrNoAdapter = errors.New("build: 没有匹配的语法适配器")

// SourceFile 是一个待扫描的源码文件。
type SourceFile struct {
	Path     string
	Language string
	Content  string
}

// SourceRef 是一次建图输入的全部源码。
type SourceRef struct {
	Root  string
	Files []SourceFile
}

// RouteSnippet 只包含语法定位信息（文件、行范围、方法、路径、源码片段），
// 不含任何语义判断。语义解释由独立的 SemanticProvider 负责（AGENTS.md 2.2）。
type RouteSnippet struct {
	AdapterName string            `json:"adapter_name"`
	FilePath    string            `json:"file_path"`
	Language    string            `json:"language"`
	StartLine   int               `json:"start_line"`
	EndLine     int               `json:"end_line"`
	Code        string            `json:"code"`
	Method      string            `json:"method"`
	Path        string            `json:"path"`
	Evidence    map[string]string `json:"evidence"`
}

// RouteID 返回稳定的 route_id。
func (s RouteSnippet) RouteID() string {
	return contract.NewRouteID(s.Method, s.Path)
}

// FrameAdapter 是稳定的适配器协议。新增框架或反编译输入只需实现本接口，
// 不得把来源特有逻辑泄漏到执行层。
type FrameAdapter interface {
	Name() string
	CanHandle(ctx context.Context, file SourceFile) bool
	Extract(ctx context.Context, files []SourceFile) ([]RouteSnippet, error)
}

// ProjectAdapter 是可选的项目级扩展点。Django 的 include() 会把路由分散到
// 多个 urlconf 文件，逐文件扫描算不出完整前缀；实现本接口的适配器会拿到
// 一次扫描的全部源码，自行做跨文件递归。其余适配器行为完全不变。
type ProjectAdapter interface {
	ExtractProject(ctx context.Context, src SourceRef) ([]RouteSnippet, error)
}

// Registry 按注册顺序选择适配器，优先级由注册顺序决定。
type Registry struct {
	mu    sync.RWMutex
	items []FrameAdapter
}

// NewRegistry 构造适配器注册表。
func NewRegistry() *Registry { return &Registry{} }

// Register 注册一个适配器。
func (r *Registry) Register(a FrameAdapter) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items = append(r.items, a)
}

// Select 返回第一个能处理该文件的适配器。
func (r *Registry) Select(ctx context.Context, file SourceFile) (FrameAdapter, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, a := range r.items {
		if a.CanHandle(ctx, file) {
			return a, true
		}
	}
	return nil, false
}

// Names 返回已注册适配器名称，供契约测试比对。
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.items))
	for _, a := range r.items {
		out = append(out, a.Name())
	}
	return out
}

// Extractor 按文件选择适配器（而非假定整个项目只有一种框架），
// 自身不含任何框架相关逻辑。
type Extractor struct{ Registry *Registry }

// Extract 扫描全部文件并合并语法片段。
func (e *Extractor) Extract(ctx context.Context, src SourceRef) ([]RouteSnippet, error) {
	if e.Registry == nil {
		return nil, fmt.Errorf("适配器注册表未初始化")
	}
	var out []RouteSnippet
	used := map[string]bool{}
	projectDone := map[FrameAdapter]bool{}
	appendSnippets := func(snippets []RouteSnippet) {
		for _, s := range snippets {
			key := s.FilePath + "|" + s.RouteID()
			if used[key] {
				continue
			}
			used[key] = true
			out = append(out, s)
		}
	}
	for _, file := range src.Files {
		adapter, ok := e.Registry.Select(ctx, file)
		if !ok {
			continue
		}
		if project, isProject := adapter.(ProjectAdapter); isProject {
			if projectDone[adapter] {
				continue // 整个项目只扫一次，而不是每个文件重复递归 include 图
			}
			projectDone[adapter] = true
			snippets, err := project.ExtractProject(ctx, src)
			if err != nil {
				return nil, err
			}
			appendSnippets(snippets)
			continue
		}
		snippets, err := adapter.Extract(ctx, []SourceFile{file})
		if err != nil {
			return nil, err
		}
		appendSnippets(snippets)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].FilePath != out[j].FilePath {
			return out[i].FilePath < out[j].FilePath
		}
		return out[i].StartLine < out[j].StartLine
	})
	return out, nil
}

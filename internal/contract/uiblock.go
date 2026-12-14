package contract

import (
	"fmt"
	"maps"
	"strings"
)

// BlockType 是服务端白名单中的 9 类 UI Block。
type BlockType string

const (
	BlockText     BlockType = "text_block"
	BlockMetric   BlockType = "metric_card"
	BlockTable    BlockType = "data_table"
	BlockEChart   BlockType = "echart_card"
	BlockConfirm  BlockType = "confirm_panel"
	BlockFilter   BlockType = "filter_form"
	BlockTimeline BlockType = "timeline_card"
	BlockDiff     BlockType = "diff_card"
	BlockA2UI     BlockType = "a2ui"
)

var blockTypes = map[BlockType]bool{
	BlockText: true, BlockMetric: true, BlockTable: true, BlockEChart: true,
	BlockConfirm: true, BlockFilter: true, BlockTimeline: true, BlockDiff: true, BlockA2UI: true,
}

// 受控 A2UI 组件只有 6 类；不允许任意组件或任意属性。
var a2uiComponentTypes = map[string]bool{
	"heading": true, "text": true, "metric": true,
	"table": true, "status": true, "button": true,
}

var a2uiPropKeys = map[string]bool{
	"id": true, "type": true, "text": true, "value": true, "label": true,
	"columns": true, "rows": true, "status": true, "disabled": true,
	"action": true, "level": true, "title": true,
}

// 明确禁止的可执行/注入键名。
var forbiddenKeys = map[string]bool{
	"html": true, "html_content": true, "script": true, "javascript": true,
	"onclick": true, "on_click": true, "v-html": true, "eval": true,
	"template": true, "dangerouslySetInnerHTML": true,
}

// A2UIComponent 是受控组件树节点。
type A2UIComponent struct {
	ID       string          `json:"id"`
	Type     string          `json:"type"`
	Props    map[string]any  `json:"props"`
	Children []A2UIComponent `json:"children"`
}

// UIBlock 是服务端生成的界面块。
// 对外序列化为扁平形状 {block_type, id, title, ...Data 顶层字段}，
// 与前端各 Block 组件（block_type + 顶层 content/metrics/columns/rows/events/items…）
// 的读取方式对齐；历史的 {type, props, data} 嵌套形状前端读不到 block_type，
// 会全部落入「暂不支持此 UI Block」。校验仍基于内部结构（Props/Data/Components）。
type UIBlock struct {
	ID         string          `json:"id"`
	Type       BlockType       `json:"block_type"`
	Title      string          `json:"title,omitempty"`
	Props      map[string]any  `json:"-"`
	Components []A2UIComponent `json:"components,omitempty"`
	Data       any             `json:"-"`
}

// MarshalJSON 把 Data 的顶层字段平铺到块顶层，并透传 Props 中约定的字段
// （format/version/surface_id 等），保证前端按 block_type + 顶层字段即可渲染。
// 若 Data 本身含 block_type/id/title 冲突键，则拒绝平铺并报错（fail-closed）。
func (b UIBlock) MarshalJSON() ([]byte, error) {
	out := map[string]any{
		"block_type": string(b.Type),
		"id":         b.ID,
	}
	if b.Title != "" {
		out["title"] = b.Title
	}
	// Props 约定字段透传：format（text_block）、version/surface_id（a2ui）等。
	for k, v := range b.Props {
		if _, dup := out[k]; dup {
			continue
		}
		out[k] = v
	}
	if b.Components != nil {
		out["components"] = b.Components
	}
	if b.Data != nil {
		data, ok := b.Data.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("UI Block Data 必须是对象才能扁平序列化，实际 %T", b.Data)
		}
		for k, v := range data {
			if _, dup := out[k]; dup {
				return nil, fmt.Errorf("UI Block Data 键 %q 与块顶层字段冲突", k)
			}
			out[k] = v
		}
	}
	return Marshal(out)
}

// UnmarshalJSON 兼容读回扁平形状（前端回传、WAL 恢复、检查点重放）：
// block_type/id/title/components 取顶层，其余顶层字段统一收进 Data；
// 旧嵌套 {type, props, data} 形状同样可读（Props/Data 原样还原）。
func (b *UIBlock) UnmarshalJSON(raw []byte) error {
	var flat map[string]any
	if err := Unmarshal(raw, &flat); err != nil {
		return fmt.Errorf("UI Block 解析失败: %w", err)
	}
	// 旧嵌套形状判定：无 block_type 键但有 type 键（新形状不会出现顶层 type）。
	// 历史落账（WAL/检查点）可能只有 type+props/components 没有 data，
	// 因此判定只看 type，不再额外要求 data 键存在。
	_, hasType := flat["type"]
	_, hasBlockType := flat["block_type"]
	if hasType && !hasBlockType {
		var legacy struct {
			ID         string          `json:"id"`
			Type       BlockType       `json:"type"`
			Title      string          `json:"title"`
			Props      map[string]any  `json:"props"`
			Components []A2UIComponent `json:"components"`
			Data       any             `json:"data"`
		}
		if err := Unmarshal(raw, &legacy); err != nil {
			return err
		}
		b.ID, b.Type, b.Title, b.Props, b.Components, b.Data =
			legacy.ID, legacy.Type, legacy.Title, legacy.Props, legacy.Components, legacy.Data
		return nil
	}
	b.Type = BlockType(stringVal(flat["block_type"]))
	b.ID = stringVal(flat["id"])
	b.Title = stringVal(flat["title"])
	delete(flat, "block_type")
	delete(flat, "id")
	delete(flat, "title")
	var comps []A2UIComponent
	if rawComps, ok := flat["components"]; ok && rawComps != nil {
		cb, err := Marshal(rawComps)
		if err != nil {
			return err
		}
		if err := Unmarshal(cb, &comps); err != nil {
			return fmt.Errorf("UI Block components 解析失败: %w", err)
		}
		delete(flat, "components")
	}
	b.Components = comps
	// format/version/surface_id 等约定透传字段回到 Props，其余顶层字段进 Data。
	b.Props = map[string]any{}
	for _, k := range []string{"format", "version", "surface_id", "message"} {
		if v, ok := flat[k]; ok {
			b.Props[k] = v
			delete(flat, k)
		}
	}
	if len(flat) > 0 {
		b.Data = flat
	}
	return nil
}

func stringVal(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// SerializeBlocks 把块列表序列化为对外扁平形状（供 SSE block_data、任务视图与 MCP 结果共用）。
func SerializeBlocks(blocks []UIBlock) []any {
	out := make([]any, 0, len(blocks))
	for _, b := range blocks {
		out = append(out, blockView(b))
	}
	return out
}

// SerializeBlock 把单个块序列化为对外扁平形状。
func SerializeBlock(b UIBlock) any {
	return blockView(b)
}

func blockView(b UIBlock) map[string]any {
	out := map[string]any{
		"block_type": string(b.Type),
		"id":         b.ID,
	}
	if b.Title != "" {
		out["title"] = b.Title
	}
	maps.Copy(out, b.Props)
	if b.Components != nil {
		out["components"] = b.Components
	}
	if data, ok := b.Data.(map[string]any); ok {
		maps.Copy(out, data)
	}
	// Data 非对象时无法平铺：保留原值到 data 键，避免静默丢数据。
	if b.Data != nil {
		if _, ok := b.Data.(map[string]any); !ok {
			out["data"] = b.Data
		}
	}
	return out
}

// BlockTypes 返回全部白名单类型，供契约测试与文档同步使用。
func BlockTypes() []BlockType {
	out := make([]BlockType, 0, len(blockTypes))
	for t := range blockTypes {
		out = append(out, t)
	}
	return out
}

// ParseUIBlock 是生成侧与输出侧共用的唯一校验入口。
// 任何 SSE/MCP/HTTP 输出都必须先经过本函数，禁止输出任意 HTML 或脚本。
func ParseUIBlock(raw []byte) (UIBlock, error) {
	var b UIBlock
	if err := Unmarshal(raw, &b); err != nil {
		return UIBlock{}, fmt.Errorf("UI Block 解析失败: %w", err)
	}
	if err := ValidateUIBlock(b); err != nil {
		return UIBlock{}, err
	}
	return b, nil
}

// ValidateUIBlock 校验块类型、属性与组件树的白名单。
func ValidateUIBlock(b UIBlock) error {
	if !blockTypes[b.Type] {
		return fmt.Errorf("未授权的 block_type %q", b.Type)
	}
	if err := validateMap(b.Props); err != nil {
		return fmt.Errorf("block props 非法: %w", err)
	}
	if err := validateValue(b.Data); err != nil {
		return fmt.Errorf("block data 非法: %w", err)
	}
	seen := map[string]bool{}
	for i := range b.Components {
		if err := validateComponent(&b.Components[i], seen); err != nil {
			return err
		}
	}
	return nil
}

func validateComponent(c *A2UIComponent, seen map[string]bool) error {
	if !a2uiComponentTypes[c.Type] {
		return fmt.Errorf("未授权的 component_type %q", c.Type)
	}
	if c.ID == "" {
		return fmt.Errorf("A2UI 组件缺少 id")
	}
	if seen[c.ID] {
		return fmt.Errorf("A2UI 组件 id 重复 %q", c.ID)
	}
	seen[c.ID] = true
	for k := range c.Props {
		if !a2uiPropKeys[k] || forbiddenKeys[k] || strings.HasPrefix(strings.ToLower(k), "on") {
			return fmt.Errorf("未授权的组件属性 %q", k)
		}
	}
	if err := validateMap(c.Props); err != nil {
		return fmt.Errorf("组件 %q 属性非法: %w", c.ID, err)
	}
	for i := range c.Children {
		if err := validateComponent(&c.Children[i], seen); err != nil {
			return err
		}
	}
	return nil
}

func validateMap(m map[string]any) error {
	for k, v := range m {
		lower := strings.ToLower(k)
		if forbiddenKeys[lower] || strings.HasPrefix(lower, "on") {
			return fmt.Errorf("禁止的键 %q", k)
		}
		if err := validateValue(v); err != nil {
			return fmt.Errorf("键 %q: %w", k, err)
		}
	}
	return nil
}

func validateValue(v any) error {
	switch x := v.(type) {
	case nil, bool, int, int64, float64:
		return nil
	case string:
		lower := strings.ToLower(x)
		for _, bad := range []string{"<script", "javascript:", "onerror=", "onload=", "v-html", "{{", "}}"} {
			if strings.Contains(lower, bad) {
				return fmt.Errorf("值含可执行内容 %q", bad)
			}
		}
		return nil
	case []any:
		for _, item := range x {
			if err := validateValue(item); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		return validateMap(x)
	default:
		return fmt.Errorf("不支持的值类型 %T", v)
	}
}

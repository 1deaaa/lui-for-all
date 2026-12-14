package contract

import (
	"fmt"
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
type UIBlock struct {
	ID         string          `json:"id"`
	Type       BlockType       `json:"type"`
	Title      string          `json:"title"`
	Props      map[string]any  `json:"props"`
	Components []A2UIComponent `json:"components"`
	Data       any             `json:"data"`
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

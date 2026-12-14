// Package contract 定义建图阶段与执行阶段之间唯一的版本化数据契约。
// 执行阶段只能依赖本包产出的契约，不得读取源码、AST 节点或绑定任何发现器内部对象。
package contract

import (
	"bytes"
	jsonv2 "encoding/json/v2"
	"fmt"
	"sort"
	"strings"

	"lui-for-all/backend/internal/jsonx"
)

// Marshal 使用 Go 1.27 的 encoding/json/v2 序列化。v2 默认忽略未知字段、
// 拒绝重复键与非法 UTF-8，既保持对既有前端的兼容，也避免静默接受脏数据。
// 经 jsonx 转发以获得 Deterministic 键序：WAL 记录与 SSE 帧对同一逻辑载荷
// 必须字节稳定，否则日志比对与指纹派生都会失去可比性。
func Marshal(v any) ([]byte, error) {
	return jsonx.Marshal(v)
}

// Unmarshal 使用 Go 1.27 的 encoding/json/v2 反序列化。
func Unmarshal(data []byte, v any) error {
	return jsonv2.Unmarshal(data, v)
}

// MarshalString 是 Marshal 的字符串便捷封装，用于 SSE data 帧与 WAL 记录。
func MarshalString(v any) (string, error) {
	b, err := Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// CanonicalJSON 生成键顺序稳定、与 Go struct 字段顺序无关的规范化 JSON。
// 契约版本号必须基于本函数的结果计算，保证「重建同一来源得到同一哈希」。
func CanonicalJSON(v any) ([]byte, error) {
	raw, err := Marshal(v)
	if err != nil {
		return nil, err
	}
	var generic any
	if err := Unmarshal(raw, &generic); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := writeCanonical(&buf, generic); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeCanonical(w *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil:
		w.WriteString("null")
	case bool:
		if x {
			w.WriteString("true")
		} else {
			w.WriteString("false")
		}
	case string:
		b, err := jsonv2.Marshal(x)
		if err != nil {
			return err
		}
		w.Write(b)
	case float64:
		b, err := jsonv2.Marshal(x)
		if err != nil {
			return err
		}
		w.Write(b)
	case float32:
		return writeCanonical(w, float64(x))
	case int:
		return writeCanonical(w, int64(x))
	case int32:
		return writeCanonical(w, int64(x))
	case int64:
		fmt.Fprint(w, x)
	case uint:
		fmt.Fprint(w, x)
	case uint64:
		fmt.Fprint(w, x)
	case []any:
		w.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				w.WriteByte(',')
			}
			if err := writeCanonical(w, item); err != nil {
				return err
			}
		}
		w.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		w.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				w.WriteByte(',')
			}
			kb, err := jsonv2.Marshal(k)
			if err != nil {
				return err
			}
			w.Write(kb)
			w.WriteByte(':')
			if err := writeCanonical(w, x[k]); err != nil {
				return err
			}
		}
		w.WriteByte('}')
	default:
		// 兜底：把未知类型再编码一次后按原始字节写入，保证不因类型差异破坏哈希稳定性。
		b, err := jsonv2.Marshal(x)
		if err != nil {
			return fmt.Errorf("规范化 JSON 失败: %w", err)
		}
		w.Write(b)
	}
	return nil
}

// LenientUnmarshal 解析 LLM 返回的非严格 JSON：剥离 markdown 代码块、
// 截取首个对象/数组的范围后再交给严格解码器。LLM 输出只能作为候选输入，
// 任何解析结果都必须再经服务端校验（AGENTS.md 2.3）。
func LenientUnmarshal(data []byte, v any) error {
	s := strings.TrimSpace(string(data))
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	if err := Unmarshal([]byte(s), v); err == nil {
		return nil
	}
	start := strings.IndexAny(s, "{[")
	end := strings.LastIndexAny(s, "}]")
	if start >= 0 && end > start {
		if err := Unmarshal([]byte(s[start:end+1]), v); err == nil {
			return nil
		}
	}
	return fmt.Errorf("无法把 LLM 输出解析为 JSON")
}

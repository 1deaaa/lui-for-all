// Package jsonx 收敛项目的 JSON 编解码策略。
//
// Go 1.27 起 encoding/json/v2 转正，编码/解码普遍更快（本机基准：
// 单帧流式分片解码 −24%，1.5 KB 对象解码 −52%，编码 −21%）。但 v2 有三处
// 与 v1 不同的语义，直接替换会引入回归：
//
//  1. 拒绝重复键 —— 第三方上游偶发重名键会让整条流式中断；
//  2. 拒绝非法 UTF-8 —— 上游把多字节字符截断在不同分片里时会出现；
//  3. map 键序不保证 —— 从 map 派生幂等键/去重键的地方会算出不稳定指纹。
//
// 因此本包只暴露三个入口，调用点不再各自 import 两个 json 包：
//
//	Marshal      v2 + Deterministic，对齐 v1 的键序行为，编码侧永远安全
//	Unmarshal    严格 v2，用于我们自己产生、自己消费的字节
//	UnmarshalLax v2 快路径 + v1 兜底，用于第三方返回的字节
//
// 基准与语义差异的固化用例见 internal/contract/json_bench_test.go 与
// jsonx_test.go。
package jsonx

import (
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
)

// Marshal 序列化。默认开启 Deterministic：v2 默认不保证 map 键序，
// 而项目里有多处「从 map 派生去重键」的逻辑（事件 DedupKey、幂等键），
// 键序漂移会让同一份数据算出不同指纹，表现为重试时重复落账。
func Marshal(v any) ([]byte, error) {
	return jsonv2.Marshal(v, jsonv2.Deterministic(true))
}

// Unmarshal 用于自有字节：v2 的严格语义在这里是优点，脏数据应当尽早暴露。
func Unmarshal(data []byte, v any) error {
	return jsonv2.Unmarshal(data, v)
}

// UnmarshalLax 用于第三方返回的字节（LLM 上游、目标系统、登录响应）。
//
// 快路径仍是 v2，正常流量不因"宽容"而变慢；只有 v2 判定为脏数据时
// 才回落 v1 的宽容语义，保证一条畸形分片不会中断整条流。
// 回落写入独立的临时变量：v2 失败时可能已部分写入 out，直接复用会留下混合状态。
func UnmarshalLax[T any](data []byte, out *T) error {
	var strict T
	if err := jsonv2.Unmarshal(data, &strict); err == nil {
		*out = strict
		return nil
	}
	var lax T
	if err := jsonv1.Unmarshal(data, &lax); err != nil {
		return err
	}
	*out = lax
	return nil
}

// Valid 判断字节是否是语法合法的 JSON（只查语法，不作语义严格性判定）。
func Valid(data []byte) bool {
	return jsontext.Value(data).IsValid()
}

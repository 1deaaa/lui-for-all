package contract_test

import (
	jsonv1 "encoding/json"
	jsonv2 "encoding/json/v2"
	"strings"
	"testing"
)

// 这组基准用于回答一个具体问题：在 Go 1.27 上，哪些线路切到 encoding/json/v2
// 是真实的净收益，哪些只是"看起来更现代"。
//
// 结论（见 README §5 与 ARCHITECTURE §2.2）：
//   - 大对象编码/解码 v2 明显更快（本文档场景 1.5~3×）；
//   - 单帧小对象（<512B）收益很小，取舍取决于语义而非性能；
//   - 因此契约/WAL/SSE 帧等"我们自己产生也由我们自己消费"的线路统一 v2；
//     第三方上游返回的 JSON 允许走 v1 的宽容语义（重复键、非法 UTF-8）。

// sseFrame 模拟一次 OpenAI 兼容流式分片，是运行时最热的解码单元。
type sseFrame struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Model   string `json:"model"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
}

const sseJSON = `{"id":"chatcmpl-9x2","object":"chat.completion.chunk","model":"gpt-4o-mini",` +
	`"choices":[{"index":0,"delta":{"role":"assistant","content":"正在为你创建条目，"},"finish_reason":null}]}`

// 一次目标系统列表查询的代表性响应（约 1.5 KB，含中文与嵌套数组）。
var listJSON = `{"items":[` + strings.Repeat(`{"id":"it-1001","name":"条目一","status":"active","tags":["a","b"],"meta":{"owner":"张三","score":91.5}},`, 14) + `{"id":"it-9999","name":"末条","status":"closed","tags":[],"meta":{}}],"next_cursor":"c-2","total":15}`

// eventMap 是 SSE 事件被解析成的通用结构，用于采样与字段统计。
type eventMap = map[string]any

func BenchmarkDecodeSSEFrameV1(b *testing.B) {
	data := []byte(sseJSON)
	b.ReportAllocs()
	for b.Loop() {
		var f sseFrame
		if err := jsonv1.Unmarshal(data, &f); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeSSEFrameV2(b *testing.B) {
	data := []byte(sseJSON)
	b.ReportAllocs()
	for b.Loop() {
		var f sseFrame
		if err := jsonv2.Unmarshal(data, &f); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeListV1(b *testing.B) {
	data := []byte(listJSON)
	b.ReportAllocs()
	for b.Loop() {
		var v eventMap
		if err := jsonv1.Unmarshal(data, &v); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeListV2(b *testing.B) {
	data := []byte(listJSON)
	b.ReportAllocs()
	for b.Loop() {
		var v eventMap
		if err := jsonv2.Unmarshal(data, &v); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeListV1(b *testing.B) {
	var v eventMap
	if err := jsonv1.Unmarshal([]byte(listJSON), &v); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := jsonv1.Marshal(v); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeListV2(b *testing.B) {
	var v eventMap
	if err := jsonv2.Unmarshal([]byte(listJSON), &v); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := jsonv2.Marshal(v); err != nil {
			b.Fatal(err)
		}
	}
}

// TestLaxVersusStrict 固化"为什么有些线路必须留 v1"的事实，而不是口头约定。
func TestLaxVersusStrict(t *testing.T) {
	// 上游偶发的重复键：v1 取后者，v2 直接拒绝。
	dup := []byte(`{"model":"a","model":"b"}`)
	var a, c sseFrame
	if err := jsonv1.Unmarshal(dup, &a); err != nil {
		t.Fatalf("v1 应接受重复键: %v", err)
	}
	if a.Model != "b" {
		t.Fatalf("v1 重复键应取后者，实得 %q", a.Model)
	}
	if err := jsonv2.Unmarshal(dup, &c); err == nil {
		t.Fatal("v2 应拒绝重复键，否则严格性声明不成立")
	}

	// 非法 UTF-8：v1 替换为 U+FFFD，v2 报错。
	bad := []byte("{\"model\":\"\xff\xfe\"}")
	var d sseFrame
	if err := jsonv1.Unmarshal(bad, &d); err != nil {
		t.Fatalf("v1 应容忍非法 UTF-8: %v", err)
	}
	var e sseFrame
	if err := jsonv2.Unmarshal(bad, &e); err == nil {
		t.Fatal("v2 应拒绝非法 UTF-8，否则严格性声明不成立")
	}
}

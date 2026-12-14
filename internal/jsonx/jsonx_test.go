package jsonx_test

import (
	"strings"
	"testing"

	"lui-for-all/backend/internal/jsonx"
)

type sample struct {
	Name  string  `json:"name"`
	Count int     `json:"count"`
	Rate  float64 `json:"rate"`
}

// TestMarshalIsDeterministic 是核心回归护栏：v2 默认不排序 map 键，
// 一旦有人把 Deterministic 去掉，从 map 派生的去重键就会开始漂移。
func TestMarshalIsDeterministic(t *testing.T) {
	m := map[string]any{
		"z": 1, "a": 2, "m": 3, "b": 4, "y": 5, "c": 6,
		"nested": map[string]any{"q": 1, "p": 2, "r": 3},
	}
	first, err := jsonx.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 200 {
		// 每次重新构造 map，逼出不同的迭代顺序。
		again, err := jsonx.Marshal(map[string]any{
			"z": 1, "a": 2, "m": 3, "b": 4, "y": 5, "c": 6,
			"nested": map[string]any{"q": 1, "p": 2, "r": 3},
		})
		if err != nil {
			t.Fatal(err)
		}
		if string(again) != string(first) {
			t.Fatalf("第 %d 次序列化键序漂移:\n%s\n%s", i, first, again)
		}
	}
}

func TestUnmarshalStrictRejectsDirty(t *testing.T) {
	var s sample
	if err := jsonx.Unmarshal([]byte(`{"name":"a","name":"b"}`), &s); err == nil {
		t.Fatal("严格解码应拒绝重复键")
	}
	if err := jsonx.Unmarshal([]byte("{\"rate\":1.0,\"rate\":2.0}"), &s); err == nil {
		t.Fatal("严格解码应拒绝重复键（第二例）")
	}
	// 未知字段仍被忽略，保持对既有客户端的兼容。
	if err := jsonx.Unmarshal([]byte(`{"name":"x","count":2,"rate":0.5,"extra":true}`), &s); err != nil {
		t.Fatalf("未知字段不应导致失败: %v", err)
	}
	if s.Name != "x" || s.Count != 2 {
		t.Fatalf("解码结果异常: %+v", s)
	}
}

// TestUnmarshalLaxAcceptsDirty 覆盖真实上游的两种脏数据。
func TestUnmarshalLaxAcceptsDirty(t *testing.T) {
	var s sample
	if err := jsonx.UnmarshalLax([]byte(`{"name":"a","name":"b","count":3}`), &s); err != nil {
		t.Fatalf("宽容解码应接受重复键: %v", err)
	}
	if s.Name != "b" || s.Count != 3 {
		t.Fatalf("重复键应取后者并保留其它字段: %+v", s)
	}

	var s2 sample
	if err := jsonx.UnmarshalLax([]byte("{\"name\":\"\xff\xfe\"}"), &s2); err != nil {
		t.Fatalf("宽容解码应接受非法 UTF-8: %v", err)
	}
	if s2.Name == "" {
		t.Fatal("非法 UTF-8 应被替换为 U+FFFD 而不是丢弃")
	}

	// 尾随逗号在 v2 里是语法错误、v1 同样拒绝——这类脏数据不该被"宽容"掩盖，
	// 否则真正的问题会在下游以更难查的形式出现。
	var s4 sample
	if err := jsonx.UnmarshalLax([]byte(`{"name":"a",}`), &s4); err == nil {
		t.Fatal("语法错误不应被宽容解码接受")
	}
}

// TestUnmarshalLaxKeepsTargetOnFailure 失败时不留下半写入状态。
func TestUnmarshalLaxKeepsTargetOnFailure(t *testing.T) {
	s := sample{Name: "keep", Count: 7}
	if err := jsonx.UnmarshalLax([]byte(`{not json`), &s); err == nil {
		t.Fatal("非法 JSON 应返回错误")
	}
	if s.Name != "keep" || s.Count != 7 {
		t.Fatalf("失败后目标被污染: %+v", s)
	}
}

// TestUnmarshalLaxMatchesStrictOnValid 正常输入必须与严格解码完全一致。
func TestUnmarshalLaxMatchesStrictOnValid(t *testing.T) {
	in := []byte(`{"name":"正常","count":42,"rate":0.25}`)
	var a, b sample
	if err := jsonx.Unmarshal(in, &a); err != nil {
		t.Fatal(err)
	}
	if err := jsonx.UnmarshalLax(in, &b); err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatalf("两条路径结果不一致: %+v vs %+v", a, b)
	}
}

// TestUnmarshalLaxIntoAny 覆盖 map[string]any 目标（SSE 事件解析的主用法）。
func TestUnmarshalLaxIntoAny(t *testing.T) {
	var v any
	if err := jsonx.UnmarshalLax([]byte("{\"a\":1,\"b\":[1,2],\"c\":{\"d\":\"\xff\"}}"), &v); err != nil {
		t.Fatalf("宽容解码到 any 失败: %v", err)
	}
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("期望 map[string]any，实得 %T", v)
	}
	if m["a"] != 1.0 {
		t.Fatalf("数字应解码为 float64，实得 %T", m["a"])
	}
}

func TestValid(t *testing.T) {
	cases := map[string]bool{
		`{"a":1}`:        true,
		`[1,2,3]`:        true,
		`null`:           true,
		`{not json`:      false,
		``:               false,
		`{"a":1,}`:       false,
		`{"a":1}{"b":2}`: false,
	}
	for in, want := range cases {
		if got := jsonx.Valid([]byte(in)); got != want {
			t.Fatalf("Valid(%q) = %v, 期望 %v", in, got, want)
		}
	}
}

func BenchmarkUnmarshalLax(b *testing.B) {
	data := []byte(strings.Repeat(`{"id":"x","ok":true}`, 1))
	b.ReportAllocs()
	for b.Loop() {
		var v map[string]any
		if err := jsonx.UnmarshalLax(data, &v); err != nil {
			b.Fatal(err)
		}
	}
}

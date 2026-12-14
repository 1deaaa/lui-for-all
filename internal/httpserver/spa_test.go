package httpserver_test

import (
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// 静态资源相关的断言与 webui 包共享同一份内嵌产物，这里验证"装进路由器"这一层：
//   - / 由内嵌产物提供（config 里的 FrontendDistDir 指向不存在的目录，即回退路径）
//   - 前端深链回退到 index.html
//   - 保留段不被前端吞掉
//   - 缺失资源返回 404 而不是入口 HTML

var assetRef = regexp.MustCompile(`src="(/assets/[^"]+\.js)"`)

func fetch(t *testing.T, h *harness, target string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, h.ts.URL+target, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, string(b)
}

func TestSPARootServedFromEmbedded(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	res, body := fetch(t, h, "/")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("根路径状态码 = %d, 期望 200", res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("Content-Type = %q, 期望 text/html", ct)
	}
	if !strings.Contains(body, `<div id="app">`) {
		t.Fatal("根路径未返回前端入口 HTML")
	}
	if cc := res.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("入口 HTML Cache-Control = %q, 期望 no-cache", cc)
	}
}

func TestSPADeepLinkFallsBack(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	res, body := fetch(t, h, "/projects/demo/chat")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("深链状态码 = %d, 期望 200", res.StatusCode)
	}
	if !strings.Contains(body, `<div id="app">`) {
		t.Fatal("深链未回退到入口 HTML")
	}
}

// TestSPAAssetServed 用入口 HTML 里真实引用的资源验证静态文件链路。
func TestSPAAssetServed(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	_, index := fetch(t, h, "/")
	m := assetRef.FindStringSubmatch(index)
	if m == nil {
		t.Fatal("入口 HTML 中没有找到 /assets/*.js 引用")
	}
	res, body := fetch(t, h, m[1])
	if res.StatusCode != http.StatusOK {
		t.Fatalf("%s 状态码 = %d, 期望 200", m[1], res.StatusCode)
	}
	if len(body) == 0 {
		t.Fatalf("%s 响应体为空", m[1])
	}
	if cc := res.Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("%s Cache-Control = %q, 期望含 immutable", m[1], cc)
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") {
		t.Fatalf("%s Content-Type = %q, 期望 text/javascript", m[1], ct)
	}
}

func TestSPAMissingAssetIs404(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	res, _ := fetch(t, h, "/assets/does-not-exist-00000000.js")
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("缺失资源状态码 = %d, 期望 404", res.StatusCode)
	}
}

// TestSPAReservedPrefixesNotSwallowed 保证未知 /api 路径不会被前端 HTML 顶替，
// 否则调用方拿到 200 + HTML，JSON 解析报错掩盖真实原因。
func TestSPAReservedPrefixesNotSwallowed(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	cases := []struct {
		target string
		token  string
	}{
		{"/api/does-not-exist", h.adminTok},
		{"/docs/nope", ""},
		{"/health/nope", ""},
	}
	for _, tc := range cases {
		status, body := h.do(t, http.MethodGet, tc.target, nil, tc.token)
		if status == http.StatusOK && strings.Contains(body, `<div id="app">`) {
			t.Fatalf("%s 被前端 HTML 吞掉（%d）", tc.target, status)
		}
	}
}

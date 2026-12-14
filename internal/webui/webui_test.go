package webui

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

// 20 MB 是"编进 exe"的体积预算。超了就该重新审视产物（多半是 sourcemap 漏了）。
const sizeBudget = 20 << 20

// 一份最小但结构完整的产物：入口、带指纹的不可变资源、小资源、非压缩类型。
var appJS = "console.log('lui');" + strings.Repeat("// padding\n", 400)

func testFS() fstest.MapFS {
	return fstest.MapFS{
		"index.html":                     {Data: []byte(`<!doctype html><div id="app"></div><script src="/assets/app-1a2b3c4d.js"></script>`)},
		"favicon.svg":                    {Data: []byte(`<svg/>`)},
		"assets/app-1a2b3c4d.js":         {Data: []byte(appJS)},
		"assets/style-9f8e7d6c.css":      {Data: []byte("body{color:#111}" + strings.Repeat("/*x*/", 300))},
		"assets/tiny-0a1b2c3d.css":       {Data: []byte("body{margin:0}")},
		"assets/logo-5e6f7a8b.png":       {Data: []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a}},
		"assets/runtime-C_s2cVnS.js":     {Data: []byte("export const r=1;")},
		"root-only.js":                   {Data: []byte("window.__cfg=1;")},
		"assets/nested/deep-abc12345.js": {Data: []byte("export default 1;")},
	}
}

func newUI(t *testing.T) *UI {
	t.Helper()
	ui, err := FromFS(testFS(), "测试")
	if err != nil {
		t.Fatalf("加载测试产物失败: %v", err)
	}
	return ui
}

func get(t *testing.T, ui *UI, target string, headers map[string]string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	ui.ServeHTTP(rec, req)
	return rec.Result()
}

func body(t *testing.T, res *http.Response) string {
	t.Helper()
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("读取响应体失败: %v", err)
	}
	return string(b)
}

// TestEmbeddedProductWithinBudget 守住"产物必须能编进 exe 且小于 20 MB"这条约束。
func TestEmbeddedProductWithinBudget(t *testing.T) {
	ui, err := Embedded()
	if err != nil {
		t.Fatalf("内嵌产物不可用，请先执行 make assets: %v", err)
	}
	files, size := ui.Stats()
	if files < 50 {
		t.Fatalf("内嵌产物只有 %d 个文件，疑似构建不完整", files)
	}
	if size > sizeBudget {
		t.Fatalf("内嵌产物 %d 字节（%.1f MB）超过 20 MB 预算", size, float64(size)/(1<<20))
	}
	for name := range ui.files {
		if strings.HasSuffix(name, ".map") {
			t.Fatalf("内嵌产物包含 sourcemap %s：请用 --sourcemap=false 构建", name)
		}
	}
	if got := ui.files[indexName]; got == nil || len(got.data) == 0 {
		t.Fatal("内嵌产物缺少 index.html")
	}
	t.Logf("内嵌产物: %d 个文件, %.2f MB", files, float64(size)/(1<<20))
}

func TestServeIndexAtRoot(t *testing.T) {
	res := get(t, newUI(t), "/", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("根路径状态码 = %d, 期望 200", res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("Content-Type = %q, 期望 text/html", ct)
	}
	if cc := res.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("index.html Cache-Control = %q, 期望 no-cache", cc)
	}
	if res.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("缺少 X-Content-Type-Options: nosniff")
	}
	if !strings.Contains(body(t, res), `id="app"`) {
		t.Fatal("根路径未返回入口 HTML")
	}
}

// TestSPAFallback 验证前端路由（无扩展名）回退到入口文件。
func TestSPAFallback(t *testing.T) {
	for _, target := range []string{"/projects/p1", "/chat/session-1?x=1", "/a/b/c/d"} {
		res := get(t, newUI(t), target, nil)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s 状态码 = %d, 期望 200", target, res.StatusCode)
		}
		if !strings.Contains(body(t, res), `id="app"`) {
			t.Fatalf("%s 未回退到入口 HTML", target)
		}
		if cc := res.Header.Get("Cache-Control"); cc != "no-cache" {
			t.Fatalf("%s Cache-Control = %q, 期望 no-cache（否则发版后深链仍是旧页面）", target, cc)
		}
	}
}

// TestImmutableAssets 验证带内容指纹的资源下发长缓存，且类型确定。
func TestImmutableAssets(t *testing.T) {
	cases := map[string]string{
		"/assets/app-1a2b3c4d.js":    "text/javascript; charset=utf-8",
		"/assets/style-9f8e7d6c.css": "text/css; charset=utf-8",
		"/assets/logo-5e6f7a8b.png":  "image/png",
	}
	for target, wantCT := range cases {
		res := get(t, newUI(t), target, nil)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s 状态码 = %d, 期望 200", target, res.StatusCode)
		}
		if ct := res.Header.Get("Content-Type"); ct != wantCT {
			t.Fatalf("%s Content-Type = %q, 期望 %q", target, ct, wantCT)
		}
		if cc := res.Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") {
			t.Fatalf("%s Cache-Control = %q, 期望含 immutable", target, cc)
		}
	}
}

// TestRootAssetIsRevalidated 验证产物根目录的文件不进长缓存：
// 那里的 URL 不随内容变化，长缓存会让发版后的旧文件赖在浏览器里。
func TestRootAssetIsRevalidated(t *testing.T) {
	res := get(t, newUI(t), "/root-only.js", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d", res.StatusCode)
	}
	if cc := res.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("根目录资源 Cache-Control = %q, 期望 no-cache", cc)
	}
}

// TestMissingAssetIs404 保证缺文件不会被入口 HTML 顶替。
func TestMissingAssetIs404(t *testing.T) {
	for _, target := range []string{"/assets/gone-99999999.js", "/logo.png", "/favicon.ico"} {
		res := get(t, newUI(t), target, nil)
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("%s 状态码 = %d, 期望 404（否则浏览器会把 HTML 当脚本执行）", target, res.StatusCode)
		}
	}
}

func TestGzipNegotiation(t *testing.T) {
	ui := newUI(t)
	raw := get(t, ui, "/assets/app-1a2b3c4d.js", nil)
	rawBody := body(t, raw)

	res := get(t, ui, "/assets/app-1a2b3c4d.js", map[string]string{"Accept-Encoding": "gzip, deflate, br"})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d", res.StatusCode)
	}
	if enc := res.Header.Get("Content-Encoding"); enc != "gzip" {
		t.Fatalf("Content-Encoding = %q, 期望 gzip", enc)
	}
	if !strings.Contains(res.Header.Get("Vary"), "Accept-Encoding") {
		t.Fatalf("Vary = %q, 期望含 Accept-Encoding", res.Header.Get("Vary"))
	}
	if res.Header.Get("ETag") == raw.Header.Get("ETag") {
		t.Fatal("gzip 与原文共用 ETag：304 会把错的编码发给客户端")
	}
	zr, err := gzip.NewReader(res.Body)
	if err != nil {
		t.Fatalf("响应体不是合法 gzip: %v", err)
	}
	plain, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("解压失败: %v", err)
	}
	if string(plain) != rawBody {
		t.Fatal("解压后与原文不一致")
	}
	if len(plain) <= 0 || !strings.Contains(rawBody, "padding") {
		t.Fatal("原文内容异常")
	}
}

func TestGzipRespectsQZero(t *testing.T) {
	res := get(t, newUI(t), "/assets/app-1a2b3c4d.js", map[string]string{"Accept-Encoding": "gzip;q=0, identity"})
	if enc := res.Header.Get("Content-Encoding"); enc != "" {
		t.Fatalf("显式拒绝 gzip 仍下发了 %q", enc)
	}
}

// TestSmallFileNotCompressed 小文件压缩反而更大，不应启用。
func TestSmallFileNotCompressed(t *testing.T) {
	res := get(t, newUI(t), "/assets/tiny-0a1b2c3d.css", map[string]string{"Accept-Encoding": "gzip"})
	if enc := res.Header.Get("Content-Encoding"); enc != "" {
		t.Fatalf("小文件被压缩（%q），与 minCompressSize 约定冲突", enc)
	}
}

// TestBinaryNotCompressed 已压缩格式（PNG）不再二次压缩。
func TestBinaryNotCompressed(t *testing.T) {
	res := get(t, newUI(t), "/assets/logo-5e6f7a8b.png", map[string]string{"Accept-Encoding": "gzip"})
	if enc := res.Header.Get("Content-Encoding"); enc != "" {
		t.Fatalf("二进制资源被二次压缩（%q）", enc)
	}
}

func TestETagNotModified(t *testing.T) {
	ui := newUI(t)
	first := get(t, ui, "/assets/style-9f8e7d6c.css", nil)
	etag := first.Header.Get("ETag")
	if etag == "" {
		t.Fatal("缺少 ETag")
	}
	res := get(t, ui, "/assets/style-9f8e7d6c.css", map[string]string{"If-None-Match": etag})
	if res.StatusCode != http.StatusNotModified {
		t.Fatalf("条件请求状态码 = %d, 期望 304", res.StatusCode)
	}
	if b := body(t, res); b != "" {
		t.Fatalf("304 不应带响应体，实得 %d 字节", len(b))
	}
}

func TestMethodNotAllowed(t *testing.T) {
	ui := newUI(t)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		req := httptest.NewRequest(method, "/", nil)
		rec := httptest.NewRecorder()
		ui.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s 状态码 = %d, 期望 405", method, rec.Code)
		}
		if rec.Header().Get("Allow") != "GET, HEAD" {
			t.Fatalf("%s 缺少 Allow 头", method)
		}
	}
}

// TestHeadHasNoBody 验证 HEAD 只回头部。
func TestHeadHasNoBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodHead, "/assets/app-1a2b3c4d.js", nil)
	rec := httptest.NewRecorder()
	newUI(t).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("HEAD 状态码=%d 体积=%d", rec.Code, rec.Body.Len())
	}
}

// TestPathTraversalConfined 验证 ".." 无法逃出产物根目录。
func TestPathTraversalConfined(t *testing.T) {
	res := get(t, newUI(t), "/../../etc/passwd", nil)
	if res.StatusCode == http.StatusOK && strings.Contains(body(t, res), "root:") {
		t.Fatal("路径穿越读到了文件系统")
	}
}

func TestOpenPrefersExternalDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>external</html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	ui := Open(dir)
	if ui == nil {
		t.Fatal("外置目录可用时返回了 nil")
	}
	if !strings.Contains(ui.Source(), "外置目录") {
		t.Fatalf("Source = %q, 期望为外置目录", ui.Source())
	}
	if !strings.Contains(body(t, get(t, ui, "/", nil)), "external") {
		t.Fatal("未使用外置目录的 index.html")
	}
}

func TestOpenFallsBackToEmbedded(t *testing.T) {
	ui := Open(filepath.Join(t.TempDir(), "不存在的目录"))
	if ui == nil {
		t.Fatal("外置目录缺失时应回退内嵌产物")
	}
	if !strings.Contains(ui.Source(), "内嵌") {
		t.Fatalf("Source = %q, 期望为内嵌", ui.Source())
	}
}

// TestFromDirRejectsIncomplete 目录存在但没有入口文件时必须报错，避免白屏无提示。
func TestFromDirRejectsIncomplete(t *testing.T) {
	if _, err := FromDir(t.TempDir()); err == nil {
		t.Fatal("空目录应返回错误")
	}
}

func TestFromFSRejectsMissingIndex(t *testing.T) {
	fsys := fstest.MapFS{"main.js": {Data: []byte("1")}}
	if _, err := FromFS(fsys, "残缺"); err == nil {
		t.Fatal("缺少 index.html 应返回错误")
	}
}

func TestIsImmutable(t *testing.T) {
	cases := map[string]bool{
		"assets/app-1a2b3c4d.js":         true,
		"assets/ChatPage-Tp-AeQ77.js":    true,
		"assets/AuditPage-Br7Q1-Je.css":  true, // 指纹本身含 '-'
		"assets/nested/deep-abc12345.js": true,
		"index.html":                     false,
		"favicon.svg":                    false,
		"root-only.js":                   false,
		"assetsx/app-1a2b3c4d.js":        false,
	}
	for name, want := range cases {
		if got := isImmutable(name); got != want {
			t.Fatalf("isImmutable(%q) = %v, 期望 %v", name, got, want)
		}
	}
}

// TestBundledAssetsAreImmutable 用真实产物校验"assets/ 即 bundler 产物"这一契约。
// 若未来构建器把未哈希文件放进 assets/，这里会失败，而不是线上静默缓存一年。
func TestBundledAssetsAreImmutable(t *testing.T) {
	ui, err := Embedded()
	if err != nil {
		t.Fatalf("内嵌产物不可用: %v", err)
	}
	checked := 0
	for name, a := range ui.files {
		if !strings.HasPrefix(name, "assets/") {
			continue
		}
		checked++
		if !a.immutable {
			t.Fatalf("bundler 产物 %s 未被判定为不可变", name)
		}
	}
	if checked < 50 {
		t.Fatalf("assets/ 下只有 %d 个文件，疑似构建不完整", checked)
	}
	// 入口文件必须每次回源校验，否则发版后用户看到的是旧页面。
	if ui.files[indexName].immutable {
		t.Fatal("index.html 不应被判定为不可变")
	}
}

func TestAcceptsGzip(t *testing.T) {
	cases := map[string]bool{
		"":              false,
		"gzip":          true,
		"deflate, gzip": true,
		"GZIP":          true,
		"gzip;q=0":      false,
		"gzip;q=0.0":    false,
		"gzip ; q=1.0":  true,
		"br, deflate":   false,
		"identity":      false,
	}
	for header, want := range cases {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		if header != "" {
			req.Header.Set("Accept-Encoding", header)
		}
		if got := acceptsGzip(req); got != want {
			t.Fatalf("acceptsGzip(%q) = %v, 期望 %v", header, got, want)
		}
	}
}

// TestConcurrentServe 并发命中同一份资源，确保压缩缓存无数据竞争。
func TestConcurrentServe(t *testing.T) {
	ui := newUI(t)
	done := make(chan struct{})
	for range 8 {
		go func() {
			defer func() { done <- struct{}{} }()
			for range 20 {
				res := get(t, ui, "/assets/app-1a2b3c4d.js", map[string]string{"Accept-Encoding": "gzip"})
				if res.StatusCode != http.StatusOK {
					t.Errorf("并发请求状态码 = %d", res.StatusCode)
					return
				}
				_, _ = io.Copy(io.Discard, res.Body)
				_ = res.Body.Close()
			}
		}()
	}
	for range 8 {
		<-done
	}
}

func BenchmarkServeImmutableGzip(b *testing.B) {
	ui, err := FromFS(testFS(), "bench")
	if err != nil {
		b.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/assets/app-1a2b3c4d.js", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		ui.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("状态码 = %d", rec.Code)
		}
		if _, err := io.Copy(io.Discard, rec.Body); err != nil {
			b.Fatal(err)
		}
	}
}

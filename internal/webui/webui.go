// Package webui 把前端构建产物编入二进制，并提供 SPA 静态资源服务。
//
// 交付目标是"一个 exe + 一个 workspace 目录"：不再需要旁挂 frontend_dist，
// 也不需要反向代理前置 nginx 才能看到界面。四条不变量：
//
//  1. 内嵌优先、可外置覆盖：默认从 embed.FS 读取产物；若 LUI_FRONTEND_DIST
//     指向含 index.html 的目录，则以该目录为准，便于现场热替换 UI 而不重编译。
//  2. 缓存随内容指纹：Vite 产出的 assets/<name>-<hash>.<ext> 视为不可变，
//     下发一年 immutable；index.html 等入口文件 no-cache + ETag，发版立即生效。
//  3. 传输按需压缩：可压缩类型在首次命中时压缩并常驻内存，压缩结果只在确实
//     更小时才启用；响应统一带 Vary: Accept-Encoding，ETag 按实际编码的字节生成。
//  4. 路由判定保守：带扩展名却未命中一律 404，绝不把 index.html 当脚本返回，
//     否则浏览器会把 HTML 当 JS 解析，报错信息与真实原因相距甚远。
//
// 注意 go:embed 的 all: 前缀：Vite 会产出以下划线开头的 chunk
// （如 _plugin-vue_export-helper-*.js），缺了 all: 这些文件不会被打包，
// 表现为线上白屏而本地正常。
package webui

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed all:static
var embedded embed.FS

const (
	// embeddedRoot 是产物在 embed.FS 内的根目录名。
	embeddedRoot = "static"
	// indexName 是 SPA 的唯一入口，缺失即视为产物不可用。
	indexName = "index.html"
	// minCompressSize 以下的文件不再压缩：gzip 头与分块开销会吃掉收益。
	minCompressSize = 1024
	// immutableMaxAge 与 Vite 的内容指纹配套，指纹变了 URL 才会变。
	immutableMaxAge = 31536000
)

// asset 是一份已载入内存的产物文件。
// 产物总量在个位数 MB，全量常驻换来零系统调用与零重复解析。
type asset struct {
	name         string
	data         []byte
	ctype        string
	modTime      time.Time
	immutable    bool
	compressible bool
	etag         string

	mu     sync.Mutex
	gz     []byte
	gzETag string
	gzDone bool
}

// UI 是前端产物视图，可安全并发使用。
type UI struct {
	files  map[string]*asset
	count  int
	bytes  int
	source string
}

// Embedded 返回编译进二进制的产物视图。
func Embedded() (*UI, error) {
	sub, err := fs.Sub(embedded, embeddedRoot)
	if err != nil {
		return nil, fmt.Errorf("定位内嵌前端目录: %w", err)
	}
	return FromFS(sub, "内嵌 embed.FS")
}

// FromDir 从磁盘目录加载产物，用于外置覆盖与本地调试。
func FromDir(dir string) (*UI, error) {
	info, err := os.Stat(filepath.Join(dir, indexName))
	if err != nil {
		return nil, fmt.Errorf("目录 %s 缺少 %s: %w", dir, indexName, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("目录 %s 中的 %s 是目录而非文件", dir, indexName)
	}
	return FromFS(os.DirFS(dir), "外置目录 "+dir)
}

// FromFS 从任意文件系统加载产物，主要供测试与嵌入式调用方使用。
func FromFS(fsys fs.FS, source string) (*UI, error) {
	ui := &UI{files: make(map[string]*asset, 512), source: source}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return fmt.Errorf("读取产物 %s: %w", p, err)
		}
		var modTime time.Time
		if info, err := d.Info(); err == nil {
			modTime = info.ModTime()
		}
		ui.files[p] = newAsset(p, data, modTime)
		ui.count++
		ui.bytes += len(data)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if _, ok := ui.files[indexName]; !ok {
		return nil, fmt.Errorf("前端产物缺少 %s", indexName)
	}
	return ui, nil
}

// Open 返回可用的产物视图：外置目录优先，不可用时回退内嵌。
// 两者都不可用时返回 nil，由调用方降级为结构化提示。
func Open(preferredDir string) *UI {
	if preferredDir != "" {
		if ui, err := FromDir(preferredDir); err == nil {
			return ui
		}
	}
	ui, err := Embedded()
	if err != nil {
		return nil
	}
	return ui
}

// Source 描述产物来源，用于启动日志。
func (u *UI) Source() string { return u.source }

// Stats 返回产物文件数与字节数。
func (u *UI) Stats() (files, bytes int) { return u.count, u.bytes }

// ServeHTTP 实现 SPA 语义的静态服务。
func (u *UI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// path.Clean 以根锚定，因此 ".." 无法逃出产物目录。
	name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if name == "" || strings.HasSuffix(name, "/") {
		name = indexName
	}
	if a, ok := u.files[name]; ok {
		u.serve(w, r, a)
		return
	}
	if path.Ext(name) != "" {
		http.NotFound(w, r)
		return
	}
	// 其余路径都是前端路由，回退入口文件。
	u.serve(w, r, u.files[indexName])
}

func (u *UI) serve(w http.ResponseWriter, r *http.Request, a *asset) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Type", a.ctype)
	// 无论本次是否压缩都必须声明，否则中间缓存会把未压缩响应喂给 gzip 客户端。
	h.Add("Vary", "Accept-Encoding")
	if a.immutable {
		h.Set("Cache-Control", "public, max-age="+strconv.Itoa(immutableMaxAge)+", immutable")
	} else {
		h.Set("Cache-Control", "no-cache")
	}

	body, etag := a.data, a.etag
	if a.compressible && len(a.data) >= minCompressSize && acceptsGzip(r) {
		if gz, ok := a.gzipped(); ok {
			body, etag = gz, a.gzETag
			h.Set("Content-Encoding", "gzip")
		}
	}
	// ETag 按实际下发的字节生成：同一 URL 的 gzip 与原文是不同表示，
	// 共享校验值会让 304 把错的编码发给客户端。
	h.Set("ETag", etag)
	// ServeContent 负责 Range、HEAD、If-None-Match 与 304；
	// 内嵌产物的 modTime 为零值，因此不会产生基于文件时间的伪 304。
	http.ServeContent(w, r, a.name, a.modTime, bytes.NewReader(body))
}

// gzipped 返回压缩表示，首次调用时压缩并缓存。
func (a *asset) gzipped() ([]byte, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.gzDone {
		a.gzDone = true
		var buf bytes.Buffer
		buf.Grow(len(a.data) / 3)
		zw, err := gzip.NewWriterLevel(&buf, gzip.DefaultCompression)
		if err == nil {
			_, werr := zw.Write(a.data)
			cerr := zw.Close()
			// 只在确实更小时采用，避免小文件反被压大。
			if werr == nil && cerr == nil && buf.Len() < len(a.data) {
				a.gz = buf.Bytes()
				a.gzETag = fingerprint(a.gz)
			}
		}
	}
	if a.gz == nil {
		return nil, false
	}
	return a.gz, true
}

func newAsset(name string, data []byte, modTime time.Time) *asset {
	return &asset{
		name:         name,
		data:         data,
		ctype:        contentType(name),
		modTime:      modTime,
		immutable:    isImmutable(name),
		compressible: isCompressible(name),
		etag:         fingerprint(data),
	}
}

// fingerprint 生成强校验值：96 位足以避免碰撞，且短到不显著增加头部体积。
func fingerprint(b []byte) string {
	sum := sha256.Sum256(b)
	return `"` + hex.EncodeToString(sum[:12]) + `"`
}

// contentType 用固定表而非 mime.TypeByExtension：后者的结果依赖系统 mime.types
// 或 Windows 注册表，同一份产物在不同机器上可能给出不同 Content-Type。
var contentTypes = map[string]string{
	".js":          "text/javascript; charset=utf-8",
	".mjs":         "text/javascript; charset=utf-8",
	".css":         "text/css; charset=utf-8",
	".html":        "text/html; charset=utf-8",
	".json":        "application/json; charset=utf-8",
	".map":         "application/json; charset=utf-8",
	".webmanifest": "application/manifest+json",
	".svg":         "image/svg+xml",
	".png":         "image/png",
	".jpg":         "image/jpeg",
	".jpeg":        "image/jpeg",
	".webp":        "image/webp",
	".gif":         "image/gif",
	".ico":         "image/x-icon",
	".woff":        "font/woff",
	".woff2":       "font/woff2",
	".ttf":         "font/ttf",
	".otf":         "font/otf",
	".txt":         "text/plain; charset=utf-8",
	".xml":         "application/xml; charset=utf-8",
	".wasm":        "application/wasm",
}

func contentType(name string) string {
	ext := strings.ToLower(path.Ext(name))
	if ct, ok := contentTypes[ext]; ok {
		return ct
	}
	if ct := mime.TypeByExtension(ext); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

var compressibleExt = map[string]bool{
	".js": true, ".mjs": true, ".css": true, ".html": true, ".json": true,
	".map": true, ".svg": true, ".txt": true, ".xml": true, ".wasm": true,
	".webmanifest": true,
}

func isCompressible(name string) bool {
	return compressibleExt[strings.ToLower(path.Ext(name))]
}

// isImmutable 判定资源可否长缓存。
//
// 依据 Vite 的产物契约而非文件名解析：bundler 生成的资源一律落在 assets/ 且
// 文件名含内容指纹（如 ChatPage-Tp-AeQ77.js、AuditPage-Br7Q1-Je.css），
// 而 public/ 下的原样拷贝只会出现在产物根目录（如 favicon.svg）。
// 反过来解析指纹是不可靠的——指纹本身就可能含 '-'，无法与普通文件名区分。
// 该契约由 TestBundledAssetsAreImmutable 对真实产物逐文件校验，一旦构建器
// 改名规则就会测试失败，而不是静默地把资源缓存一年。
func isImmutable(name string) bool {
	return strings.HasPrefix(name, "assets/")
}

// acceptsGzip 解析 Accept-Encoding，正确处理 gzip;q=0 这类显式拒绝。
func acceptsGzip(r *http.Request) bool {
	header := r.Header.Get("Accept-Encoding")
	if header == "" {
		return false
	}
	for part := range strings.SplitSeq(header, ",") {
		token, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(token), "gzip") {
			continue
		}
		params = strings.TrimSpace(params)
		if rest, ok := strings.CutPrefix(params, "q="); ok {
			if q, err := strconv.ParseFloat(strings.TrimSpace(rest), 64); err == nil {
				return q > 0
			}
		}
		return true
	}
	return false
}

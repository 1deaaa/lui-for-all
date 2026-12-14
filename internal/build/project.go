package build

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// djangoAdapter 复刻 DjangoUrlconfAdapter 的项目级解析：
// include() 把路由树分散到多个 urlconf 文件，必须跨文件递归拼接前缀，
// 并把 view 函数体作为代码证据带回（Python 版由 _resolve_view + query 完成）。
type djangoAdapter struct{ *patternAdapter }

var (
	djangoMethodsRe = regexp.MustCompile(`methods\s*=\s*\[([^\]]+)\]`)
	djangoVerbRe    = regexp.MustCompile(`["'](GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS)["']`)
	djangoViewFnRe  = regexp.MustCompile(`^\s*(?:async\s+)?def\s+(\w+)\s*\(`)
	// 对齐 Python as_view({'get':'list'})：取 as_view 内字典的键为方法表。
	djangoAsViewRe    = regexp.MustCompile(`\.as_view\s*\((.*)\)\s*$`)
	djangoAsViewKeyRe = regexp.MustCompile(`["']([A-Za-z]+)["']\s*:`)
	goHandlerArgRe    = regexp.MustCompile(`\(\s*"[^"]+"\s*,\s*([\w.]+)\s*\)`)
	goFuncDeclRe      = regexp.MustCompile(`^\s*func\s+(?:\([^)]*\)\s*)?(\w+)\s*\(`)
)

// moduleKey 把相对路径转成 Python 模块名（app/urls.py -> app.urls）。
func moduleKey(path string) string {
	clean := strings.TrimSuffix(filepath.ToSlash(path), ".py")
	clean = strings.TrimSuffix(clean, "/__init__")
	return strings.ReplaceAll(clean, "/", ".")
}

// callInner 取调用表达式括号内的参数文本，按字符串与嵌套括号正确处理。
func callInner(call string) string {
	start := strings.IndexByte(call, '(')
	if start < 0 {
		return ""
	}
	depth, quote, escaped := 0, byte(0), false
	for i := start; i < len(call); i++ {
		c := call[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'', '`':
			quote = c
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return call[start+1 : i]
			}
		}
	}
	return call[start+1:]
}

func methodsFromCall(call, viewCode string) []string {
	out := []string{}
	// 对齐 Python as_view({'get':'list'})：字典键即显式方法表。
	if m := djangoAsViewRe.FindStringSubmatch(call); m != nil {
		for _, k := range djangoAsViewKeyRe.FindAllStringSubmatch(m[1], -1) {
			up := strings.ToUpper(k[1])
			switch up {
			case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS":
				out = append(out, up)
			}
		}
		if len(out) > 0 {
			return dedupeMethods(out)
		}
	}
	for _, text := range []string{call, viewCode} {
		for _, m := range djangoMethodsRe.FindAllStringSubmatch(text, -1) {
			for _, v := range djangoVerbRe.FindAllStringSubmatch(strings.ToUpper(m[1]), -1) {
				out = append(out, v[1])
			}
		}
		if strings.Contains(text, "@require_POST") {
			out = append(out, "POST")
		}
		if strings.Contains(text, "@require_safe") {
			out = append(out, "GET")
		}
	}
	if len(out) == 0 {
		return []string{"GET"}
	}
	return dedupeMethods(out)
}

func dedupeMethods(out []string) []string {
	seen := map[string]bool{}
	unique := out[:0]
	for _, m := range out {
		if !seen[m] {
			seen[m] = true
			unique = append(unique, m)
		}
	}
	return unique
}

// resolveViewCode 按 views.order_list 之类的表达式找到目标文件里的函数体。
func resolveViewCode(expr string, files map[string]SourceFile, modules map[string]string, current string) string {
	expr = strings.TrimSpace(expr)
	parts := strings.Split(expr, ".")
	fn := parts[len(parts)-1]
	if fn == "" {
		return ""
	}
	mod := strings.Join(parts[:len(parts)-1], ".")
	candidates := []string{}
	if mod == "" {
		candidates = append(candidates, current)
	} else {
		if p, ok := modules[mod]; ok {
			candidates = append(candidates, p)
		}
		// views.order_list 相对于当前 urlconf 所在的包，而不是 urls 模块本身。
		pkg := moduleKey(current)
		if idx := strings.LastIndexByte(pkg, '.'); idx >= 0 {
			pkg = pkg[:idx]
		}
		if p, ok := modules[pkg+"."+mod]; ok {
			candidates = append(candidates, p)
		}
		if p := resolveModule(mod, modules); p != "" {
			candidates = append(candidates, p)
		}
	}
	for _, path := range candidates {
		f, ok := files[path]
		if !ok {
			continue
		}
		v := newLineView(f.Content)
		for i := 0; i < v.size(); i++ {
			m := djangoViewFnRe.FindStringSubmatch(v.line(i))
			if len(m) < 2 || m[1] != fn {
				continue
			}
			start, end := pythonBlock(v, i)
			return "# " + path + "\n" + v.span(start, end)
		}
	}
	// 兜底：不求模块名，直接按函数名找（常见于同文件内定义 view）。
	for _, f := range files {
		v := newLineView(f.Content)
		for i := 0; i < v.size(); i++ {
			m := djangoViewFnRe.FindStringSubmatch(v.line(i))
			if len(m) < 2 || m[1] != fn {
				continue
			}
			start, end := pythonBlock(v, i)
			return "# " + f.Path + "\n" + v.span(start, end)
		}
	}
	return ""
}

// resolveModule 先按全名找，再按模块后缀找。扫描根目录往往不是 Python 包根，
// include("shop.urls") 实际落在 <root>/shop/urls.py，全名永远匹配不上。
func resolveModule(mod string, modules map[string]string) string {
	if path, ok := modules[mod]; ok {
		return path
	}
	suffix := "." + mod
	for name, path := range modules {
		if strings.HasSuffix(name, suffix) {
			return path
		}
	}
	return ""
}

// ExtractProject 走完整 include 图，输出带完整前缀与 view 函数体的片段。
func (d *djangoAdapter) ExtractProject(ctx context.Context, src SourceRef) ([]RouteSnippet, error) {
	files := map[string]SourceFile{}
	modules := map[string]string{}
	for _, f := range src.Files {
		if strings.ToLower(filepath.Ext(f.Path)) != ".py" {
			continue
		}
		files[f.Path] = f
		modules[moduleKey(f.Path)] = f.Path
	}
	var out []RouteSnippet
	visited := map[string]bool{}
	var walk func(path, prefix string, depth int)

	walk = func(path, prefix string, depth int) {
		if depth > 8 || ctx.Err() != nil {
			return
		}
		key := path + "|" + prefix
		if visited[key] {
			return // include 成环时止步
		}
		visited[key] = true
		f, ok := files[path]
		if !ok {
			return
		}
		v := newLineView(f.Content)
		for i := 0; i < v.size(); {
			if !djangoPathCallRe.MatchString(v.line(i)) {
				i++
				continue
			}
			start, end := flatBlock(v, i)
			call := v.span(start, end)
			args := splitTopLevelArgs(callInner(call))
			if len(args) < 2 {
				i = max(i+1, end+1)
				continue
			}
			full := joinRoutePaths(prefix, normalizeRoutePath(args[0]))
			if inc := djangoIncludeRe.FindStringSubmatch(args[1]); len(inc) > 1 {
				if target := resolveModule(inc[1], modules); target != "" {
					walk(target, full, depth+1)
				} else if target := resolveModule(inc[1]+".urls", modules); target != "" {
					walk(target, full, depth+1)
				}
				i = max(i+1, end+1)
				continue
			}
			viewCode := resolveViewCode(args[1], files, modules, path)
			code := strings.TrimSpace(call)
			if viewCode != "" {
				code += "\n\n" + viewCode
			}
			for _, method := range methodsFromCall(call, viewCode) {
				out = append(out, RouteSnippet{
					AdapterName: "django_urlconf",
					FilePath:    path,
					Language:    "python",
					StartLine:   start + 1,
					EndLine:     end + 1,
					Code:        code,
					Method:      method,
					Path:        full,
					Evidence: map[string]string{
						"rule":          "django_include_graph",
						"line":          fmt.Sprintf("%d", start+1),
						"block":         fmt.Sprintf("%d", end-start+1),
						"prefix":        prefix,
						"view_resolved": fmt.Sprintf("%t", viewCode != ""),
					},
				})
			}
			i = max(i+1, end+1)
		}
	}

	// 根 urlconf：含 urlpatterns 且不被其它文件 include 的文件都作为入口。
	for path, f := range files {
		if strings.Contains(f.Content, "urlpatterns") {
			walk(path, "/", 0)
		}
	}
	return out, nil
}

// attachGoHandlers 把 r.GET("/x", handler) 指向的 func handler(...) {...}
// 并进片段。Python 版 GoWebAdapter 用 (function_declaration) @function 建索引
// 做同一件事；少了它，请求体字段推断只能看到一行注册代码。
func attachGoHandlers(file SourceFile, snippets []RouteSnippet) []RouteSnippet {
	v := newLineView(file.Content)
	funcs := map[string]string{}
	for i := 0; i < v.size(); i++ {
		m := goFuncDeclRe.FindStringSubmatch(v.line(i))
		if len(m) < 2 {
			continue
		}
		start, end := goFuncBlock(v, i)
		funcs[m[1]] = fmt.Sprintf("// %s:%d\n%s", file.Path, start+1, v.span(start, end))
	}
	for i := range snippets {
		m := goHandlerArgRe.FindStringSubmatch(snippets[i].Code)
		if len(m) < 2 {
			continue
		}
		name := m[1]
		if idx := strings.LastIndexByte(name, '.'); idx >= 0 {
			name = name[idx+1:]
		}
		if body, ok := funcs[name]; ok {
			snippets[i].Code += "\n\n" + body
			snippets[i].Evidence["handler"] = name
		}
	}
	return snippets
}

func goFuncBlock(v lineView, def int) (int, int) {
	for j := def; j < min(v.size(), def+8); j++ {
		if strings.Contains(v.line(j), "{") {
			if end, ok := braceEnd(v, j); ok {
				return def, end
			}
			return def, j
		}
	}
	return def, def
}

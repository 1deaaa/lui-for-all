package build

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// routeRule 描述一条语法定位规则。适配器只做「定位」，不做「解释」。
type routeRule struct {
	name        string
	re          *regexp.Regexp
	methodGroup int // 0 表示使用固定 method
	method      string
	pathGroup   int // 0 表示根路径
	targetGroup int // 0 表示不用按路由变量查前缀
}

type patternAdapter struct {
	name       string
	exts       map[string]string // 扩展名 -> 语言
	markers    []string
	rules      []routeRule
	blockStyle string // python | brace | flat
}

func (p *patternAdapter) Name() string { return p.name }

func (p *patternAdapter) CanHandle(ctx context.Context, file SourceFile) bool {
	if _, ok := p.exts[strings.ToLower(filepath.Ext(file.Path))]; !ok {
		return false
	}
	for _, marker := range p.markers {
		if strings.Contains(file.Content, marker) {
			return true
		}
	}
	return false
}

// Extract 逐文件做结构化扫描：命中声明后收完整代码块，而不是只取命中行。
// 这与 Python 版 tree-sitter 的 decorated_definition / method_declaration 捕获等价。
func (p *patternAdapter) Extract(ctx context.Context, files []SourceFile) ([]RouteSnippet, error) {
	var all []RouteSnippet
	for _, file := range files {
		out, err := p.extractFile(ctx, file)
		if err != nil {
			return nil, err
		}
		if p.name == "go_web" {
			out = attachGoHandlers(file, out)
		}
		all = append(all, out...)
	}
	return all, nil
}

func (p *patternAdapter) extractFile(ctx context.Context, file SourceFile) ([]RouteSnippet, error) {
	var out []RouteSnippet
	language := file.Language
	if language == "" {
		language = p.exts[strings.ToLower(filepath.Ext(file.Path))]
	}
	v := newLineView(file.Content)
	prefixes := collectPrefixes(p.name, v)
	for i := 0; i < v.size(); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		matched := false
		// 3 行窗口：注解与路径经常被拆到多行书写。但匹配必须**起始于
		// 窗口第一行**，否则 urlpatterns 之类无关行会因为下一行有 path(...)
		// 而被误判成路由，并把上一函数的 return 语句并进代码片段。
		window := v.window(i, 3)
		firstLine := v.line(i)
		for _, ruleDef := range p.rules {
			loc := ruleDef.re.FindStringSubmatchIndex(window)
			if loc == nil || loc[0] >= len(firstLine) {
				continue
			}
			lead := strings.TrimSpace(firstLine[:loc[0]])
			if lead != "" && !strings.HasSuffix(lead, "=") &&
				!strings.HasSuffix(lead, "(") && !strings.HasSuffix(lead, ",") {
				continue
			}
			if (ruleDef.name == "spring_mapping" || ruleDef.name == "spring_empty" ||
				ruleDef.name == "aspnet_attribute" || ruleDef.name == "aspnet_empty") &&
				isClassLevelAnnotation(v, i) {
				continue // 类级 @RequestMapping / [Route] 只作前缀，不是路由
			}
			m := ruleDef.re.FindStringSubmatch(window)
			method := ruleDef.method
			if ruleDef.methodGroup > 0 && ruleDef.methodGroup < len(m) {
				method = normalizeMethod(m[ruleDef.methodGroup])
			}
			path := "/"
			if ruleDef.pathGroup > 0 && ruleDef.pathGroup < len(m) {
				path = normalizeRoutePath(m[ruleDef.pathGroup])
			}
			target := ""
			if ruleDef.targetGroup > 0 && ruleDef.targetGroup < len(m) {
				target = m[ruleDef.targetGroup]
			}
			prefix := prefixes.forTarget(target)
			if prefix != "" && prefix != "/" {
				path = joinRoutePaths(prefix, path)
			}
			start, end := blockRange(v, i, p.blockStyle)
			base := RouteSnippet{
				AdapterName: p.name,
				FilePath:    file.Path,
				Language:    language,
				StartLine:   start + 1,
				EndLine:     end + 1,
				Code:        strings.TrimSpace(v.span(start, end)),
				Method:      method,
				Path:        path,
				Evidence: map[string]string{
					"rule":   ruleDef.name,
					"line":   fmt.Sprintf("%d", i+1),
					"block":  fmt.Sprintf("%d", end-start+1),
					"prefix": prefix,
				},
			}
			// 对齐 Python _extract_methods_from_args：@app.route methods=[...]
			// 按方法展开多条；无 methods 时默认 GET。
			if ruleDef.name == "flask_route" {
				for _, m := range flaskRouteMethods(window) {
					cp := base
					cp.Method = m
					out = append(out, cp)
				}
			} else if ruleDef.name == "aspnet_mapmethods" {
				for _, m := range aspnetMapMethods(window) {
					cp := base
					cp.Method = m
					out = append(out, cp)
				}
			} else {
				out = append(out, base)
			}
			matched = true
			// 跳过整个声明块，避免函数体里的相似调用被重复识别。
			i = max(end+1, i+1)
			break
		}
		if !matched {
			i++
		}
	}
	return out, nil
}

// isClassLevelAnnotation 区分类级注解（@RequestMapping / [Route]）与方法级注解。
// 类级注解只贡献路径前缀，不该产生一条假路由。
func isClassLevelAnnotation(v lineView, hit int) bool {
	for j := hit + 1; j < min(v.size(), hit+6); j++ {
		t := strings.TrimSpace(v.line(j))
		if t == "" || strings.HasPrefix(t, "//") {
			continue
		}
		if strings.Contains(t, "class ") || strings.HasPrefix(t, "interface ") {
			return true
		}
		if strings.Contains(t, "(") && (strings.Contains(t, "public ") ||
			strings.Contains(t, "private ") || strings.Contains(t, "protected ") ||
			strings.Contains(t, "func ")) {
			return false
		}
	}
	return false
}

func blockRange(v lineView, hit int, style string) (int, int) {
	switch style {
	case "python":
		return pythonBlock(v, hit)
	case "flat":
		return flatBlock(v, hit)
	default:
		return braceBlock(v, hit)
	}
}

func normalizeMethod(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	switch {
	case strings.HasPrefix(s, "HTTP"):
		s = strings.TrimPrefix(s, "HTTP")
	case strings.HasPrefix(s, "MAP"):
		s = strings.TrimPrefix(s, "MAP")
	case strings.HasSuffix(s, "MAPPING"):
		s = strings.TrimSuffix(s, "MAPPING")
	}
	switch s {
	case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS":
		return s
	case "REQUEST", "HANDLE", "HANDLEFUNC", "ALL":
		return "GET"
	default:
		return "GET"
	}
}

// aspnetMapMethods 对齐 Python _MAP_METHODS_RE：
// 从 new[]{"GET","POST"} 提取方法表，无合法方法时返回空（调用方丢弃）。
func aspnetMapMethods(window string) []string {
	out := []string{}
	for _, tok := range regexp.MustCompile(`"([A-Za-z]+)"`).FindAllStringSubmatch(window, -1) {
		up := strings.ToUpper(tok[1])
		switch up {
		case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS":
			out = append(out, up)
		}
	}
	return out
}

// flaskRouteMethods 对齐 Python _extract_methods_from_args：
// 从 methods=[...] 提取方法表，无 methods 时默认 GET。
func flaskRouteMethods(window string) []string {
	re := regexp.MustCompile(`(?i)methods\s*=\s*\[([^\]]*)\]`)
	m := re.FindStringSubmatch(window)
	if m == nil {
		return []string{"GET"}
	}
	out := []string{}
	for _, tok := range regexp.MustCompile(`[A-Za-z]+`).FindAllString(m[1], -1) {
		up := strings.ToUpper(tok)
		switch up {
		case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS":
			out = append(out, up)
		}
	}
	if len(out) == 0 {
		return []string{"GET"}
	}
	return out
}

func rule(name, expr string, methodGroup int, method string, pathGroup int) routeRule {
	return ruleT(name, expr, methodGroup, method, pathGroup, 0)
}

func ruleT(name, expr string, methodGroup int, method string, pathGroup, targetGroup int) routeRule {
	return routeRule{
		name: name, re: regexp.MustCompile(expr), methodGroup: methodGroup,
		method: method, pathGroup: pathGroup, targetGroup: targetGroup,
	}
}

// DefaultRegistry 注册 6 个框架派系的结构化语法适配器。
// 输出与 Python 版 tree-sitter query 等价（完整声明块 + 前缀 + 归一化路径），
// 但实现是纯 Go：替换成 cgo 绑定只需另写一个 build.FrameAdapter 并注册。
func DefaultRegistry() *Registry {
	r := NewRegistry()

	r.Register(&djangoAdapter{patternAdapter: &patternAdapter{
		name:       "django_urlconf",
		exts:       map[string]string{".py": "python"},
		markers:    []string{"urlpatterns", "django.urls", "re_path("},
		rules:      []routeRule{rule("django_path", `\b(?:path|re_path|url)\(\s*(r?["'][^"']*["'])`, 0, "GET", 1)},
		blockStyle: "flat",
	}})

	r.Register(&patternAdapter{
		name:    "python_decorator",
		exts:    map[string]string{".py": "python"},
		markers: []string{"@app.", "@router.", "@api.", "@bp.", "@blueprint.", "FastAPI(", "APIRouter("},
		rules: []routeRule{
			ruleT("decorator_route", `@(\w+)\.(get|post|put|patch|delete|head|options)\(\s*["']([^"']+)["']`, 2, "", 3, 1),
			// 对齐 Python _ROUTE_DECORATOR_RE：@app.route / @api.route 支持
			// methods=[...] 多方法，后处理按 methods 展开多条。
			ruleT("flask_route", `@(\w+)\.(?:route|api_route)\(\s*["']([^"']+)["']`, 0, "", 2, 1),
		},
		blockStyle: "python",
	})

	r.Register(&patternAdapter{
		name:    "java_spring",
		exts:    map[string]string{".java": "java"},
		markers: []string{"@GetMapping", "@PostMapping", "@RequestMapping", "RestController"},
		rules: []routeRule{
			rule("spring_mapping", `@(GetMapping|PostMapping|PutMapping|PatchMapping|DeleteMapping|RequestMapping)\(\s*(?:path\s*=\s*|value\s*=\s*)?["']([^"']+)["']`, 1, "", 2),
			rule("spring_empty", `@(GetMapping|PostMapping|PutMapping|PatchMapping|DeleteMapping|RequestMapping)\(\s*\)`, 1, "", 0),
		},
		blockStyle: "brace",
	})

	r.Register(&patternAdapter{
		name:    "aspnet_core",
		exts:    map[string]string{".cs": "csharp"},
		markers: []string{"[HttpGet", "[HttpPost", "MapGet(", "MapPost(", "Controller"},
		rules: []routeRule{
			rule("aspnet_attribute", `\[Http(Get|Post|Put|Patch|Delete)\(\s*"([^"]+)"\)\]`, 1, "", 2),
			ruleT("aspnet_minimal", `(\w+)\.Map(Get|Post|Put|Patch|Delete)\(\s*"([^"]+)"`, 2, "", 3, 1),
			rule("aspnet_empty", `\[Http(Get|Post|Put|Patch|Delete)\]`, 1, "", 0),
			// 对齐 Python _MAP_METHODS_RE：MapMethods("/x", new[]{"GET","POST"}, h)
			// 后处理按方法数组展开多条。
			ruleT("aspnet_mapmethods", `(\w+)\.MapMethods\(\s*"([^"]+)"\s*,`, 0, "", 2, 1),
		},
		blockStyle: "brace",
	})

	r.Register(&patternAdapter{
		name:    "nodejs_typescript",
		exts:    map[string]string{".ts": "typescript", ".tsx": "typescript", ".mts": "typescript", ".cts": "typescript", ".js": "javascript", ".jsx": "javascript", ".mjs": "javascript", ".cjs": "javascript"},
		markers: []string{"express", "Router(", "@Get(", "app.get(", "router.post(", "fastify.", ".get("},
		rules: []routeRule{
			ruleT("express_route", `(\w+)\.(get|post|put|patch|delete)\(\s*["'\x60]([^"'\x60]+)["'\x60]`, 2, "", 3, 1),
			rule("nest_decorator", `@(Get|Post|Put|Patch|Delete)\(\s*["']([^"']+)["']`, 1, "", 2),
			rule("nest_empty", `@(Get|Post|Put|Patch|Delete)\(\s*\)`, 1, "", 0),
		},
		blockStyle: "brace",
	})

	r.Register(&patternAdapter{
		name:    "go_web",
		exts:    map[string]string{".go": "go"},
		markers: []string{"gin.", "echo.", "fiber.", "chi.", "http.HandleFunc", ".GET(", ".POST("},
		rules: []routeRule{
			ruleT("go_method_route", `(\w+)\.(GET|POST|PUT|PATCH|DELETE)\(\s*"([^"]+)"`, 2, "", 3, 1),
			rule("net_http_handle", `http\.HandleFunc\(\s*"([^"]+)"`, 0, "GET", 1),
		},
		blockStyle: "brace",
	})
	return r
}

var sourceExts = map[string]string{
	".py": "python", ".ts": "typescript", ".tsx": "typescript", ".mts": "typescript",
	".cts": "typescript", ".js": "javascript", ".jsx": "javascript",
	".mjs": "javascript", ".cjs": "javascript", ".java": "java",
	".cs": "csharp", ".go": "go",
}

var skippedDirs = map[string]bool{
	".git": true, "node_modules": true, "vendor": true, "dist": true,
	"build": true, "__pycache__": true, ".venv": true, "bin": true, "obj": true,
	// 对齐 Python base.py：测试夹具与迁移目录不计入建图。
	"test": true, "tests": true, "__tests__": true, "spec": true,
	"__specs__": true, "alembic": true, "migrations": true,
}

// ReadSource 读取源码目录，限制文件数量与体积，避免把大型片段带入建图证据。
func ReadSource(root string, maxFiles int, maxBytes int64) (SourceRef, error) {
	ref := SourceRef{Root: root}
	if maxFiles <= 0 {
		maxFiles = 500
	}
	if maxBytes <= 0 {
		maxBytes = 512 * 1024
	}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skippedDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		lang, ok := sourceExts[strings.ToLower(filepath.Ext(path))]
		if !ok {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > maxBytes {
			return nil
		}
		if len(ref.Files) >= maxFiles {
			return filepath.SkipAll
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			rel = path
		}
		ref.Files = append(ref.Files, SourceFile{
			Path: filepath.ToSlash(rel), Language: lang, Content: string(content),
		})
		return nil
	})
	if err != nil {
		return SourceRef{}, fmt.Errorf("读取源码目录失败: %w", err)
	}
	return ref, nil
}

package build

import (
	"regexp"
	"strings"
)

// 结构化语法扫描层
// =================
// Python 原版用 tree-sitter 的 S 表达式 Query 定位语法节点，再由适配器把
// captures 还原成 RouteSnippet。Go 版不引入 cgo（保住单体 exe 免 C 运行时、
// 可交叉编译、Docker 无需 gcc），改为在纯 Go 里复刻**同一份输出**：
//
//	完整声明块（装饰器 + 签名 + 函数体）、真实行范围、类级/路由级前缀、
//	跨语言参数归一、OpenAPI ↔ 源码的模糊路径匹配。
//
// 这里只做「定位」，不做「解释」：不判断安全等级、不推断业务语义。
// 与 Python 版 _fallback_extract_all_routes 的区别是：降级路径是兜底，
// 而这里是唯一实现，因此块范围、前缀与路径归一化都必须覆盖到位。

// lineView 是源码的行级视图。所有行号在离开本文件前统一转成 1-based。
type lineView struct{ lines []string }

func newLineView(content string) lineView {
	text := strings.ReplaceAll(content, "\r\n", "\n")
	return lineView{lines: strings.Split(text, "\n")}
}

func (v lineView) size() int { return len(v.lines) }

func (v lineView) line(i int) string {
	if i < 0 || i >= len(v.lines) {
		return ""
	}
	return v.lines[i]
}

// span 返回 [a, b] 闭区间的原文（0-based 行号）。
func (v lineView) span(a, b int) string {
	if a < 0 {
		a = 0
	}
	if b >= len(v.lines) {
		b = len(v.lines) - 1
	}
	if a > b {
		return ""
	}
	return strings.Join(v.lines[a:b+1], "\n")
}

// window 把连续 n 行拼成一段，让正则可以匹配跨行书写的注解/装饰器。
func (v lineView) window(i, n int) string {
	if i < 0 {
		i = 0
	}
	end := min(i+n, len(v.lines))
	if i >= end {
		return ""
	}
	return strings.Join(v.lines[i:end], "\n")
}

func leadingIndent(line string) int {
	n := 0
	for _, c := range line {
		switch c {
		case ' ':
			n++
		case '\t':
			n += 4
		default:
			return n
		}
	}
	return n
}

func isNoiseLine(line string) bool {
	t := strings.TrimSpace(line)
	return t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "//") ||
		strings.HasPrefix(t, "/*") || strings.HasPrefix(t, "*")
}

// scanState 跨行保存词法状态，避免字符串/注释里的括号干扰块匹配。
type scanState struct {
	quote  byte
	escape bool
	block  bool
}

type bracketDelta struct {
	curly, paren, square int
	openCurly, openParen int
}

// scanLine 统计一行的括号净变化。python=true 时把 # 视为行注释。
func scanLine(line string, st *scanState, python bool) bracketDelta {
	var d bracketDelta
	for i := 0; i < len(line); i++ {
		c := line[i]
		if st.block {
			if c == '*' && i+1 < len(line) && line[i+1] == '/' {
				st.block = false
				i++
			}
			continue
		}
		if st.quote != 0 {
			if st.escape {
				st.escape = false
				continue
			}
			if c == '\\' {
				st.escape = true
				continue
			}
			if c == st.quote {
				st.quote = 0
			}
			continue
		}
		if c == '/' && i+1 < len(line) && line[i+1] == '/' {
			break
		}
		if c == '/' && i+1 < len(line) && line[i+1] == '*' {
			st.block = true
			i++
			continue
		}
		if python && c == '#' {
			break
		}
		if c == '"' || c == '\'' || c == '`' {
			st.quote = c
			continue
		}
		switch c {
		case '{':
			d.curly++
			d.openCurly++
		case '}':
			d.curly--
		case '(':
			d.paren++
			d.openParen++
		case ')':
			d.paren--
		case '[':
			d.square++
		case ']':
			d.square--
		}
	}
	return d
}

var pyDeclRe = regexp.MustCompile(`^\s*(?:async\s+)?def\s+\w+|^\s*class\s+\w+`)

// pythonBlock 复刻 tree-sitter 的 (decorated_definition ...) 捕获：
// 向上收全部装饰器（含多行参数），向下按缩进收整个函数体。
func pythonBlock(v lineView, hit int) (int, int) {
	defIdx := -1
	for j := hit; j < min(v.size(), hit+30); j++ {
		if pyDeclRe.MatchString(v.line(j)) {
			defIdx = j
			break
		}
		trimmed := strings.TrimSpace(v.line(j))
		if j > hit && trimmed != "" && !strings.HasPrefix(trimmed, "@") &&
			!strings.HasPrefix(trimmed, ")") && !strings.HasPrefix(trimmed, "]") &&
			!strings.HasPrefix(trimmed, "#") && !strings.HasSuffix(trimmed, ",") &&
			!strings.HasSuffix(trimmed, "(") && !strings.Contains(trimmed, "=") {
			// 装饰器参数结束后就应紧跟 def；遇到无关语句说明这不是装饰器。
			if !strings.Contains(v.line(j), `"`) && !strings.Contains(v.line(j), "'") {
				break
			}
		}
	}
	if defIdx < 0 {
		return hit, hit
	}
	// 只向上收紧邻的装饰器行。放宽到「括号续行/缩进行」会把上一个函数体
	// 的尾部误并进当前片段（实测 fastapi 夹具出现过 return 语句被吞的情况）。
	start := hit
	for start > 0 && hit-start < 12 {
		prev := strings.TrimSpace(v.line(start - 1))
		if !strings.HasPrefix(prev, "@") {
			break
		}
		start--
	}
	base := leadingIndent(v.line(defIdx))
	end := defIdx
	for k := defIdx + 1; k < v.size(); k++ {
		ln := v.line(k)
		if isNoiseLine(ln) {
			continue
		}
		if leadingIndent(ln) <= base {
			break
		}
		end = k
	}
	return start, end
}

// parenEnd 找圆括号闭合位置，用于跨行书写的调用/装饰器参数。
func parenEnd(v lineView, from int) (int, bool) {
	st := &scanState{}
	depth, started := 0, false
	for j := from; j < min(v.size(), from+40); j++ {
		d := scanLine(v.line(j), st, false)
		if d.openParen > 0 {
			started = true
		}
		depth += d.paren
		if started && depth <= 0 {
			return j, true
		}
	}
	return from, false
}

// braceEnd 找花括号块结束位置（忽略字符串/注释里的括号）。
func braceEnd(v lineView, from int) (int, bool) {
	st := &scanState{}
	depth, started := 0, false
	for j := from; j < min(v.size(), from+300); j++ {
		d := scanLine(v.line(j), st, false)
		if d.openCurly > 0 {
			started = true
		}
		depth += d.curly
		if started && depth <= 0 {
			return j, true
		}
	}
	return from, false
}

// braceBlock 处理花括号语言（Java / C# / TS / JS / Go）的声明块。
// 命中注解时向下找方法体；命中调用时按圆括号平衡收整条语句。
func braceBlock(v lineView, hit int) (int, int) {
	// 只收紧邻注解/特性行，绝不把赋值语句、上一个方法体收进来。
	start := hit
	for start > 0 && hit-start < 12 {
		prev := strings.TrimSpace(v.line(start - 1))
		if !strings.HasPrefix(prev, "@") && !strings.HasPrefix(prev, "[") {
			break
		}
		start--
	}
	annotation := strings.HasPrefix(strings.TrimSpace(v.line(hit)), "@") ||
		strings.HasPrefix(strings.TrimSpace(v.line(hit)), "[")
	if annotation {
		// 注解可能跨行，先跳过它的参数，再找紧随其后的方法/类体。
		body := hit
		for j := hit; j < min(v.size(), hit+20); j++ {
			if strings.Contains(v.line(j), "{") {
				body = j
				break
			}
			if j > hit && (strings.Contains(v.line(j), "=>") || strings.Contains(v.line(j), ";")) {
				return start, j
			}
			body = j
		}
		if end, ok := braceEnd(v, body); ok {
			return start, max(end, hit)
		}
		return start, body
	}
	if end, ok := parenEnd(v, hit); ok {
		// 回调体写在圆括号之后（Express 的 (req,res) => { ... }）。
		if end+1 < v.size() && strings.Contains(v.line(end), "{") {
			if be, ok2 := braceEnd(v, end); ok2 {
				return start, be
			}
		}
		return start, end
	}
	return start, hit
}

// flatBlock 用于 Django urlpatterns 这类「一行一个调用」的声明。
func flatBlock(v lineView, hit int) (int, int) {
	if end, ok := parenEnd(v, hit); ok {
		return hit, end
	}
	return hit, hit
}

// splitTopLevelArgs 按顶层逗号切分参数，跳过引号、字符串与嵌套括号。
func splitTopLevelArgs(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	var out []string
	start, depth := 0, 0
	var quote byte
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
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
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	out = append(out, strings.TrimSpace(s[start:]))
	return out
}

func stripQuotes(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		first, last := s[0], s[len(s)-1]
		if (first == '"' && last == '"') || (first == '\'' && last == '\'') || (first == '`' && last == '`') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

var (
	angleParamRe  = regexp.MustCompile(`<(?:\w+:)?(\w+)>`)
	typedParamRe  = regexp.MustCompile(`\{(\w+):[^}]+\}`)
	djangoNamedRe = regexp.MustCompile(`\(\?P<(\w+)>[^)]*\)`)
	djangoClassRe = regexp.MustCompile(`\[[^\]]*\]`)
	// 对齐 Python _convert_django_route：无名组 (.*) 归一为 {param}。
	djangoAnonRe = regexp.MustCompile(`\([^)]*\)`)
)

// normalizeRoutePath 把各框架的路由写法归一成 OpenAPI 风格：
// :id / <int:id> / (?P<id>[0-9]+) / {id:int} -> {id}，并去掉 Django 的 ^...$ 锚点。
func normalizeRoutePath(p string) string {
	p = stripQuotes(p)
	if p == "" {
		return "/"
	}
	// Django re_path 的正则字面量（如 ^orders/(?P<pk>[0-9]+)/$）不是字符串字面量，
	// 先按命名组还原，再清掉剩余字符类与锚点。
	if strings.Contains(p, "(?P<") || strings.HasPrefix(p, "^") || strings.HasPrefix(p, "r\"") {
		p = djangoNamedRe.ReplaceAllString(p, "{$1}")
		p = djangoClassRe.ReplaceAllString(p, "x")
		// 无名组 (.*) 归一为 {param}，对齐 Python _convert_django_route。
		p = djangoAnonRe.ReplaceAllString(p, "{param}")
		p = strings.ReplaceAll(p, `\`, "")
		p = strings.TrimPrefix(p, "r")
		p = stripQuotes(p)
		p = strings.Trim(p, "^$")
	}
	p = angleParamRe.ReplaceAllString(p, "{$1}")
	p = typedParamRe.ReplaceAllString(p, "{$1}")
	// Express 的 :id 只认「整段以冒号开头」。若用行内正则，会把
	// <int:id> / {id:int} 里的冒号也吃掉，产出 <int{id}> 这种坏路径。
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		if len(seg) > 1 && seg[0] == ':' {
			segs[i] = "{" + seg[1:] + "}"
		}
	}
	p = strings.Join(segs, "/")
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return p
}

// joinRoutePaths 拼接类级/路由级前缀与子路径。
func joinRoutePaths(prefix, path string) string {
	left, right := normalizeRoutePath(prefix), normalizeRoutePath(path)
	if left == "/" {
		return right
	}
	if right == "/" {
		return left
	}
	return normalizeRoutePath(strings.TrimSuffix(left, "/") + "/" + strings.TrimPrefix(right, "/"))
}

// routePathRegexp 把路径参数编译为 [^/]+，兼容大小写不敏感的静态段。
func routePathRegexp(p string) *regexp.Regexp {
	p = normalizeRoutePath(p)
	var b strings.Builder
	b.WriteString("(?i)^")
	for seg := range strings.SplitSeq(strings.Trim(p, "/"), "/") {
		if seg == "" {
			continue
		}
		b.WriteByte('/')
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			b.WriteString("[^/]+")
		} else {
			b.WriteString(regexp.QuoteMeta(seg))
		}
	}
	if b.Len() == 5 { // 只有 "(?i)^"
		b.WriteByte('/')
	}
	b.WriteString("/?$")
	return regexp.MustCompile(b.String())
}

// pathMatches 复刻 Python 版 path_matches：把 OpenAPI 路由与源码声明对齐，
// 允许源码省略 controller/router 前缀，且参数写法不同。
func pathMatches(codePath, targetPath string) bool {
	code, target := normalizeRoutePath(codePath), normalizeRoutePath(targetPath)
	if strings.TrimSuffix(code, "/") == strings.TrimSuffix(target, "/") {
		return true
	}
	if routePathRegexp(target).MatchString(code) || routePathRegexp(code).MatchString(target) {
		return true
	}
	codeSegs := strings.Split(strings.Trim(code, "/"), "/")
	targetSegs := strings.Split(strings.Trim(target, "/"), "/")
	if len(codeSegs) == 0 || len(codeSegs) > len(targetSegs) {
		return false
	}
	suffix := targetSegs[len(targetSegs)-len(codeSegs):]
	if !routePathRegexp("/" + strings.Join(suffix, "/")).MatchString(code) {
		return false
	}
	staticMatch := false
	for i, seg := range codeSegs {
		if strings.HasPrefix(seg, "{") {
			continue
		}
		if strings.EqualFold(seg, suffix[i]) {
			staticMatch = true
		} else {
			return false
		}
	}
	return staticMatch
}

// prefixSet 是一次扫描得到的路径前缀表：全局（类级）与按路由变量名分组。
type prefixSet struct {
	global  string
	targets map[string]string
}

func (p prefixSet) forTarget(target string) string {
	if target != "" {
		if v, ok := p.targets[target]; ok {
			return joinRoutePaths(p.global, v)
		}
	}
	return p.global
}

var (
	routerDeclRe     = regexp.MustCompile(`(\w+)\s*=\s*(?:APIRouter|Blueprint)\s*\(`)
	prefixArgRe      = regexp.MustCompile(`(?:prefix|url_prefix)\s*=\s*["'\x60]([^"'\x60]*)["'\x60]`)
	springClassRe    = regexp.MustCompile(`@RequestMapping\s*\(\s*(?:path|value)?\s*=?\s*["']([^"']+)["']`)
	aspnetRouteRe    = regexp.MustCompile(`\[Route\s*\(\s*"([^"]+)"\s*\)\]`)
	aspnetClassRe    = regexp.MustCompile(`class\s+(\w+)Controller\b`)
	nestControllerRe = regexp.MustCompile(`@Controller\s*\(\s*["'\x60]([^"'\x60]*)["'\x60]\s*\)`)
	expressMountRe   = regexp.MustCompile(`\w+\.use\s*\(\s*["'\x60]([^"'\x60]+)["'\x60]\s*,\s*(\w+)\s*\)`)
	goGroupRe        = regexp.MustCompile(`(\w+)\s*:?=\s*\w+\.Group\s*\(\s*"([^"]+)"`)
	djangoIncludeRe  = regexp.MustCompile(`\binclude\s*\(\s*["']([\w.]+)["']\s*\)`)
	djangoPathCallRe = regexp.MustCompile(`\b(?:re_path|path|url)\s*\(`)
)

// collectPrefixes 解析各框架的类级/路由级前缀，对应 Python 版
// _extract_class_prefix / _extract_router_prefixes / _extract_controller_prefix。
func collectPrefixes(name string, v lineView) prefixSet {
	full := v.span(0, v.size()-1)
	out := prefixSet{targets: map[string]string{}}
	switch name {
	case "python_decorator":
		// APIRouter(prefix=...) 可能多行书写，取声明后的窗口查 prefix=。
		for _, loc := range routerDeclRe.FindAllStringSubmatchIndex(full, -1) {
			name := full[loc[2]:loc[3]]
			tail := full[loc[1]:min(len(full), loc[1]+400)]
			if pm := prefixArgRe.FindStringSubmatch(tail); len(pm) > 1 {
				out.targets[name] = normalizeRoutePath(pm[1])
			}
		}
	case "java_spring":
		if m := springClassRe.FindStringSubmatch(full); len(m) > 1 {
			out.global = normalizeRoutePath(m[1])
		}
	case "aspnet_core":
		if m := aspnetRouteRe.FindStringSubmatch(full); len(m) > 1 {
			route := m[1]
			if cn := aspnetClassRe.FindStringSubmatch(full); len(cn) > 1 {
				route = strings.ReplaceAll(route, "[controller]", strings.ToLower(cn[1]))
			}
			out.global = normalizeRoutePath(route)
		}
	case "nodejs_typescript":
		if m := nestControllerRe.FindStringSubmatch(full); len(m) > 1 {
			out.global = normalizeRoutePath(m[1])
		}
		for _, m := range expressMountRe.FindAllStringSubmatch(full, -1) {
			out.targets[m[2]] = normalizeRoutePath(m[1])
		}
	case "go_web":
		for _, m := range goGroupRe.FindAllStringSubmatch(full, -1) {
			out.targets[m[1]] = normalizeRoutePath(m[2])
		}
	}
	return out
}

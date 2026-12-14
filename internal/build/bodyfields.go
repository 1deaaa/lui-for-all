package build

import (
	"regexp"
	"sort"
	"strings"

	"lui-for-all/backend/internal/contract"
)

// 本文件实现 6 个语言专用请求体字段提取器，与 Python 原版
// semantic_ingestor._extract_request_body_fields 的六大分派一一对应。
// 在「定位字段」之外，进一步从类型标注、默认值字面量、optional/required
// 标记收敛出真实 Type（str/int/float/bool/object/array）与 Required，
// 不再把所有字段一律标成 str + false。
// 只做语法定位与类型收敛，业务语义解释仍由 CapabilityAnalyzer 负责。

// bodyFieldBlacklist 过滤语言关键字与访问器噪声，避免把
// req.body / .get() / ToString() / class 等语法成分误当请求体字段。
// 业务常见名（id / name / type / status / value 等）一律保留。
var bodyFieldBlacklist = map[string]bool{
	// 请求容器与访问器噪声（沿用原版语义）
	"body": true, "data": true, "json": true, "get": true, "set": true,
	"len": true, "string": true, "to_string": true, "tostring": true,
	"url": true, "params": true, "query": true, "headers": true,
	"header": true, "gettype": true, "equals": true, "gethashcode": true,
	"hashcode": true, "getclass": true,
	// Python 关键字与内建
	"def": true, "class": true, "return": true, "import": true, "from": true,
	"pass": true, "lambda": true, "yield": true, "async": true, "await": true,
	"self": true, "cls": true, "request": true, "response": true, "req": true,
	"res": true, "none": true, "true": true, "false": true, "null": true,
	"nil": true, "undefined": true, "if": true, "else": true, "elif": true,
	"for": true, "while": true, "try": true, "except": true, "finally": true,
	"raise": true, "with": true, "as": true, "global": true, "nonlocal": true,
	"print": true, "and": true, "or": true, "not": true, "is": true, "in": true,
	// Java / C# / TS / Go 关键字
	"public": true, "private": true, "protected": true, "static": true,
	"final": true, "void": true, "new": true, "this": true, "base": true,
	"var": true, "val": true, "const": true, "let": true, "function": true,
	"interface": true, "enum": true, "struct": true, "namespace": true,
	"using": true, "package": true, "extends": true, "implements": true,
	"override": true, "virtual": true, "abstract": true, "typeof": true,
	"instanceof": true, "func": true, "chan": true, "range": true,
	"defer": true, "select": true, "switch": true, "case": true,
	"break": true, "continue": true, "fallthrough": true, "append": true,
	"make": true, "panic": true, "recover": true, "ctx": true, "context": true,
}

var (
	identFullRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	identHeadRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*`)
	identTailRe = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\s*$`)
	numRe       = regexp.MustCompile(`^-?\d+(\.\d+)?([eE][+-]?\d+)?$`)

	// Python：函数签名、Pydantic 模型类、Body/Field 标注与 request.data 访问。
	pySigRe      = regexp.MustCompile(`(?s)(?:async\s+)?def\s+\w+\s*\((.*?)\)\s*(?:->[^:]*)?:`)
	pyClassRe    = regexp.MustCompile(`^\s*class\s+\w+\s*\([^)]*BaseModel[^)]*\)\s*:`)
	pyAliasRe    = regexp.MustCompile(`alias\s*=\s*["']([A-Za-z_][A-Za-z0-9_]*)["']`)
	pyBodyNameRe = regexp.MustCompile(`(?:Body|Field)\(\s*["']([A-Za-z_][A-Za-z0-9_]*)["']`)
	reqGetRe     = regexp.MustCompile(`request\.(?:data|POST|GET|body)\.get\(\s*["']([A-Za-z_][A-Za-z0-9_]*)["']\s*(?:,\s*([^)]*))?\)`)
	reqIndexRe   = regexp.MustCompile(`request\.(?:data|POST|GET|body)\[\s*["']([A-Za-z_][A-Za-z0-9_]*)["']\s*\]`)
	djangoFormRe = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\s*=\s*forms\.(CharField|IntegerField|FloatField|BooleanField|JSONField|ChoiceField)\(`)

	// TypeScript / JavaScript：req.body、解构、zod / joi schema、interface。
	tsTypedBodyRe   = regexp.MustCompile(`(?:const|let|var)\s+\w+\s*:\s*([\w\[\]<>.,| ]+?)\s*=\s*(?:req|request)\.body\.([A-Za-z_][A-Za-z0-9_]*)`)
	tsBodyDotRe     = regexp.MustCompile(`\b(?:req|request)\.body\.([A-Za-z_][A-Za-z0-9_]*)\b`)
	tsDestructureRe = regexp.MustCompile(`(?:const|let|var)\s*\{([^}]+)\}\s*=\s*(?:req|request)\.body\b`)
	tsBodyVarRe     = regexp.MustCompile(`(?:const|let|var)\s+([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(?:req|request)\.body\b`)
	tsNestBodyRe    = regexp.MustCompile(`@Body\s*\([^)]*\)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	zodFieldRe      = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\s*:\s*z\.(string|number|boolean|array|object|record|enum|date|bigint|int|any)\(\s*\{?([^,\n}]*)`)
	joiFieldRe      = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\s*:\s*Joi\.(string|number|boolean|array|object|any)\(\)([^,\n}]*)`)
	tsIfaceRe       = regexp.MustCompile(`^\s*(?:export\s+)?interface\s+\w+\s*\{`)

	// Java：@RequestBody DTO 与 getter/isXxx。
	javaNotNullRe = regexp.MustCompile(`^@(?:NotNull|NonNull|NotBlank|NotEmpty|Required)\b`)
	javaFieldRe   = regexp.MustCompile(`^\s*(?:private|protected|public)\s+(?:final\s+|static\s+)*([\w.$]+(?:<[^>]*>)?(?:\[\])?)\s+([A-Za-z_][A-Za-z0-9_]*)\s*(?:=[^;]*)?;`)
	javaBodyRe    = regexp.MustCompile(`@RequestBody\s+[A-Za-z_][\w.<>\[\],?]*\s+([A-Za-z_][A-Za-z0-9_]*)`)

	// C#：[FromBody]、lambda 复杂类型参数、自动属性。
	csRequiredRe = regexp.MustCompile(`^\[(?:Required|BindRequired)`)
	csPropRe     = regexp.MustCompile(`^(?:public|internal|protected)\s+(?:virtual\s+|override\s+|required\s+|static\s+)*([\w.<>\[\],?]+)\s+([A-Za-z_][A-Za-z0-9_]*)\s*\{\s*get;`)
	csFromBodyRe = regexp.MustCompile(`\[FromBody\]\s*[A-Za-z_][\w.<>\[\],?]*\s+([A-Za-z_][A-Za-z0-9_]*)`)
	csLambdaRe   = regexp.MustCompile(`\(([^()]+)\)\s*=>`)
	csAttrRe     = regexp.MustCompile(`\[[^\]]*\]`)

	// Go：BindJSON/ShouldBindJSON 与 struct 的 json tag。
	goStructRe  = regexp.MustCompile(`type\s+\w+\s+struct\s*\{([^}]*)\}`)
	goJSONTagRe = regexp.MustCompile("`json:\"([^\",]+)")
	goBindRe    = regexp.MustCompile(`(?:BindJSON|ShouldBindJSON|Decode|BodyParser)\s*\(\s*&([A-Za-z_][A-Za-z0-9_]*)\s*\)`)
)

// fieldDraft 是字段提取的中间表示：携带类型标注、默认值字面量与
// 显式必填/可选线索，由 refineField 统一收敛成契约里的真实 Type / Required。
type fieldDraft struct {
	annotation string
	defaultVal string
	required   *bool
}

type fieldCollector struct {
	seen map[string]fieldDraft
}

func newFieldCollector() *fieldCollector {
	return &fieldCollector{seen: map[string]fieldDraft{}}
}

// add 登记一个字段候选；同名候选来自多处时合并信息，保留更具体的类型。
func (c *fieldCollector) add(name, annotation, defaultVal string, required *bool) {
	name = strings.TrimSpace(name)
	if !identFullRe.MatchString(name) || len(name) > 64 {
		return
	}
	if bodyFieldBlacklist[strings.ToLower(name)] {
		return
	}
	next := fieldDraft{
		annotation: strings.TrimSpace(annotation),
		defaultVal: strings.TrimSpace(defaultVal),
		required:   required,
	}
	if old, ok := c.seen[name]; ok {
		next = mergeDraft(old, next)
	}
	c.seen[name] = next
}

func mergeDraft(old, next fieldDraft) fieldDraft {
	out := old
	if typeSpecificity(next.annotation) > typeSpecificity(out.annotation) {
		out.annotation = next.annotation
	}
	if out.defaultVal == "" {
		out.defaultVal = next.defaultVal
	}
	if next.required != nil {
		// 显式必填优先于显式可选，避免合并后把必填字段误标成可选。
		if out.required == nil || (*next.required && !*out.required) {
			out.required = next.required
		}
	}
	return out
}

func typeSpecificity(annotation string) int {
	if annotation == "" {
		return 0
	}
	if inferType(annotation, "") == "str" {
		return 1
	}
	return 2
}

// parseParam 解析「name[: 类型][= 默认值」形态的声明，供函数签名参数、
// Pydantic 字段行、TS interface 属性共用。按顶层等号切分，避开嵌套括号。
func parseParam(part string) (name, annotation, defaultVal string, ok bool) {
	p := strings.TrimSpace(part)
	if p == "" || strings.HasPrefix(p, "*") {
		return "", "", "", false
	}
	head := identHeadRe.FindString(p)
	if head == "" {
		return "", "", "", false
	}
	name = head
	rest := p[len(head):]
	if i := strings.Index(rest, "="); i >= 0 {
		defaultVal = strings.TrimSpace(rest[i+1:])
		rest = rest[:i]
	}
	rest = strings.TrimSpace(rest)
	if strings.HasPrefix(rest, ":") {
		annotation = strings.TrimSpace(rest[1:])
	}
	return name, annotation, defaultVal, true
}

// inferType 从类型标注优先、默认值字面量其次，收敛出契约里的类型名。
func inferType(annotation, defaultVal string) string {
	a := strings.ToLower(strings.TrimSpace(annotation))
	a = strings.ReplaceAll(a, "?", "")
	switch {
	case strings.HasPrefix(a, "*"), strings.HasPrefix(a, "[]"),
		containsAny(a, "[]", "list<", "list[", "array", "slice", "seq[", "set<", "tuple", "ienumerable", "icollection", "ilist", "z.array", "joi.array"):
		return "array"
	case containsAny(a, "dict", "map[", "map<", "map ", "record<", "z.object", "z.record", "joi.object", "struct", "interface", "json", "object", "z.any", "joi.any", " any"):
		return "object"
	case containsAny(a, "bool", "boolean", "z.boolean", "joi.boolean"):
		return "bool"
	case containsAny(a, "int", "integer", "long", "short", "byte", "bigint", "uint", "z.int", "z.bigint"):
		return "int"
	case containsAny(a, "float", "double", "decimal", "number", "z.number", "joi.number"):
		return "float"
	case containsAny(a, "str", "string", "char", "text", "uuid", "date", "datetime", "email", "z.string", "joi.string", "z.date", "enum"):
		return "str"
	}
	if t := literalType(defaultVal); t != "" {
		return t
	}
	return "str"
}

func literalType(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || v == "..." {
		return ""
	}
	low := strings.ToLower(v)
	if low == "true" || low == "false" {
		return "bool"
	}
	if low == "none" || low == "null" || low == "nil" || low == "undefined" || low == "nan" {
		return ""
	}
	if strings.HasPrefix(v, "\"") || strings.HasPrefix(v, "'") || strings.HasPrefix(v, "`") {
		return "str"
	}
	if strings.HasPrefix(v, "[") || strings.HasPrefix(low, "list(") || strings.HasPrefix(low, "array(") {
		return "array"
	}
	if strings.HasPrefix(v, "{") || strings.HasPrefix(low, "dict(") || strings.HasPrefix(low, "map(") {
		return "object"
	}
	if numRe.MatchString(v) {
		if strings.ContainsAny(v, ".eE") {
			return "float"
		}
		return "int"
	}
	return ""
}

// inferRequired 从显式标记、optional/nullable 线索与默认值推断必填性。
// 没有任何可选线索时按必填处理，与原版规则一致。
func inferRequired(d fieldDraft) bool {
	if d.required != nil {
		return *d.required
	}
	ann := strings.ToLower(strings.TrimSpace(d.annotation))
	if strings.HasSuffix(ann, "?") || strings.Contains(ann, "optional") || strings.Contains(ann, "nullable") {
		return false
	}
	if d.defaultVal != "" {
		if strings.TrimSpace(d.defaultVal) == "..." {
			return true
		}
		return false
	}
	return true
}

func refineField(name string, d fieldDraft) contract.RequestField {
	return contract.RequestField{
		Name:     name,
		Type:     inferType(d.annotation, d.defaultVal),
		Required: inferRequired(d),
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

func boolPtr(v bool) *bool { return &v }

// ---------------------------------------------------------------- Python（FastAPI / Pydantic）

func (c *fieldCollector) python(code string) {
	modelVars := []string{}
	if m := pySigRe.FindStringSubmatch(code); len(m) > 1 {
		for _, part := range splitTopLevelArgs(m[1]) {
			if strings.Contains(part, "Depends(") {
				// Depends 属于依赖注入，不映射为请求体字段。
				continue
			}
			name, ann, def, ok := parseParam(part)
			if !ok {
				continue
			}
			if strings.Contains(def, "Body(") || (ann != "" && ann[0] >= 'A' && ann[0] <= 'Z') {
				modelVars = append(modelVars, name)
			}
			c.addPythonParam(name, ann, def)
		}
	}
	// Pydantic 模型类字段
	lines := strings.Split(code, "\n")
	inModel, baseIndent := false, 0
	for _, line := range lines {
		if pyClassRe.MatchString(line) {
			inModel, baseIndent = true, leadingIndent(line)
			continue
		}
		if !inModel {
			continue
		}
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if leadingIndent(line) <= baseIndent {
			inModel = false
			continue
		}
		name, ann, def, ok := parseParam(t)
		if !ok {
			continue
		}
		c.addPythonParam(name, ann, def)
	}
	// 模型变量的 var.field 访问（保留原版跨字段定位能力）
	for _, v := range modelVars {
		re := regexp.MustCompile(`\b` + regexp.QuoteMeta(v) + `\.([A-Za-z_][A-Za-z0-9_]*)\b`)
		for _, f := range re.FindAllStringSubmatch(code, -1) {
			c.add(f[1], "", "", nil)
		}
	}
	// FastAPI 视图里也可能直接读 request.data
	c.requestAccess(code)
}

// addPythonParam 处理 Body(...) / Field(...) 包装器：解析别名与必填标记。
func (c *fieldCollector) addPythonParam(name, annotation, def string) {
	var required *bool
	if strings.Contains(def, "Body(") || strings.Contains(def, "Field(") {
		if am := pyAliasRe.FindStringSubmatch(def); len(am) > 1 {
			name = am[1]
		} else if bm := pyBodyNameRe.FindStringSubmatch(def); len(bm) > 1 {
			name = bm[1]
		}
		switch {
		case strings.Contains(def, "...") || strings.Contains(def, "required=True"):
			required = boolPtr(true)
		case strings.Contains(def, "None") || strings.Contains(def, "default"):
			required = boolPtr(false)
		}
		def = ""
	}
	c.add(name, annotation, def, required)
}

// ---------------------------------------------------------------- TypeScript / JavaScript

func (c *fieldCollector) nodejs(code string) {
	for _, m := range tsTypedBodyRe.FindAllStringSubmatch(code, -1) {
		c.add(m[2], m[1], "", nil)
	}
	for _, m := range tsBodyDotRe.FindAllStringSubmatch(code, -1) {
		c.add(m[1], "", "", nil)
	}
	for _, block := range tsDestructureRe.FindAllStringSubmatch(code, -1) {
		for _, raw := range strings.Split(block[1], ",") {
			seg := strings.TrimSpace(raw)
			if seg == "" {
				continue
			}
			// name: alias 取原名；name = default 取默认值推断类型与必填性。
			if i := strings.Index(seg, ":"); i >= 0 {
				seg = strings.TrimSpace(seg[:i])
			}
			name, def := seg, ""
			if i := strings.Index(seg, "="); i >= 0 {
				name, def = strings.TrimSpace(seg[:i]), strings.TrimSpace(seg[i+1:])
			}
			c.add(name, "", def, nil)
		}
	}
	bodyVars := map[string]bool{}
	for _, m := range tsBodyVarRe.FindAllStringSubmatch(code, -1) {
		bodyVars[m[1]] = true
	}
	for _, m := range tsNestBodyRe.FindAllStringSubmatch(code, -1) {
		bodyVars[m[1]] = true
	}
	c.collectMemberAccess(bodyVars, code)
	// zod schema
	for _, m := range zodFieldRe.FindAllStringSubmatch(code, -1) {
		annotation := "z." + m[2] + "()" + m[3]
		tail := strings.ToLower(m[3])
		required := !containsAny(tail, ".optional(", ".default(", ".nullable(")
		c.add(m[1], annotation, "", boolPtr(required))
	}
	// joi schema：默认可选，显式 .required() 才必填
	for _, m := range joiFieldRe.FindAllStringSubmatch(code, -1) {
		annotation := "Joi." + m[2] + "()" + m[3]
		required := strings.Contains(strings.ToLower(m[3]), ".required(")
		c.add(m[1], annotation, "", boolPtr(required))
	}
	// TypeScript interface 属性
	lines := strings.Split(code, "\n")
	inIface, baseIndent := false, 0
	for _, line := range lines {
		if tsIfaceRe.MatchString(line) {
			inIface, baseIndent = true, leadingIndent(line)
			continue
		}
		if !inIface {
			continue
		}
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "//") {
			continue
		}
		if leadingIndent(line) <= baseIndent || strings.HasPrefix(t, "}") {
			inIface = false
			continue
		}
		optional := false
		seg := t
		qi, ci := strings.Index(seg, "?"), strings.Index(seg, ":")
		if qi >= 0 && (ci < 0 || qi < ci) {
			optional = true
			seg = seg[:qi] + seg[qi+1:]
		}
		name, ann, def, ok := parseParam(strings.TrimSuffix(seg, ";"))
		if !ok {
			continue
		}
		var required *bool
		if optional {
			required = boolPtr(false)
		}
		c.add(name, ann, def, required)
	}
}

// ---------------------------------------------------------------- Java（Spring）

func (c *fieldCollector) java(code string) {
	lines := strings.Split(code, "\n")
	pendingRequired := false
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if javaNotNullRe.MatchString(t) {
			pendingRequired = true
			continue
		}
		if m := javaFieldRe.FindStringSubmatch(line); len(m) > 2 {
			name, ann := m[2], m[1]
			var required *bool
			if pendingRequired {
				required = boolPtr(true)
			}
			def := ""
			if i := strings.Index(t, "="); i >= 0 {
				if j := strings.Index(t, ";"); j > i {
					def = strings.TrimSpace(t[i+1 : j])
				}
			}
			c.add(name, ann, def, required)
			pendingRequired = false
			continue
		}
		if t != "" && !strings.HasPrefix(t, "@") && !strings.HasPrefix(t, "//") {
			pendingRequired = false
		}
	}
	bodyVars := map[string]bool{}
	for _, m := range javaBodyRe.FindAllStringSubmatch(code, -1) {
		bodyVars[m[1]] = true
	}
	for v := range bodyVars {
		quoted := regexp.QuoteMeta(v)
		getRe := regexp.MustCompile(`\b` + quoted + `\.get([A-Z][A-Za-z0-9_]*)\s*\(`)
		for _, g := range getRe.FindAllStringSubmatch(code, -1) {
			c.add(lowerFirst(g[1]), "", "", nil)
		}
		isRe := regexp.MustCompile(`\b` + quoted + `\.is([A-Z][A-Za-z0-9_]*)\s*\(`)
		for _, g := range isRe.FindAllStringSubmatch(code, -1) {
			c.add(lowerFirst(g[1]), "bool", "", nil)
		}
		methodRe := regexp.MustCompile(`\b` + quoted + `\.([a-z][A-Za-z0-9_]*)\s*\(`)
		for _, g := range methodRe.FindAllStringSubmatch(code, -1) {
			// getXxx / isXxx / setXxx 已由上面的 getter 规则处理，这里只收
			// 无前缀的属性访问方法（如 Lombok 的 dto.name()），避免假字段。
			m := g[1]
			if strings.HasPrefix(m, "get") || strings.HasPrefix(m, "is") ||
				strings.HasPrefix(m, "set") || strings.HasPrefix(m, "has") {
				continue
			}
			c.add(m, "", "", nil)
		}
	}
}

// ---------------------------------------------------------------- C#（ASP.NET Core）

func (c *fieldCollector) csharp(code string) {
	lines := strings.Split(code, "\n")
	pendingRequired := false
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if csRequiredRe.MatchString(t) {
			pendingRequired = true
			continue
		}
		if m := csPropRe.FindStringSubmatch(t); len(m) > 2 {
			name, ann := m[2], m[1]
			var required *bool
			if pendingRequired {
				required = boolPtr(true)
			}
			if strings.HasSuffix(ann, "?") {
				required = boolPtr(false)
			}
			c.add(name, ann, "", required)
			c.add(lowerFirst(name), ann, "", required)
			pendingRequired = false
			continue
		}
		if t != "" && !strings.HasPrefix(t, "[") && !strings.HasPrefix(t, "//") {
			pendingRequired = false
		}
	}
	bodyVars := map[string]bool{}
	for _, m := range csFromBodyRe.FindAllStringSubmatch(code, -1) {
		bodyVars[m[1]] = true
	}
	for _, m := range csLambdaRe.FindAllStringSubmatch(code, -1) {
		for _, part := range splitTopLevelArgs(m[1]) {
			p := strings.TrimSpace(csAttrRe.ReplaceAllString(part, ""))
			tail := identTailRe.FindStringSubmatch(p)
			if len(tail) < 2 {
				continue
			}
			name := tail[1]
			typePart := strings.TrimSpace(strings.TrimSuffix(p, name))
			if looksComplexType(typePart) {
				bodyVars[name] = true
			}
		}
	}
	for v := range bodyVars {
		c.collectMemberAccess(map[string]bool{v: true}, code)
	}
}

func looksComplexType(typePart string) bool {
	t := strings.TrimSpace(strings.ReplaceAll(typePart, "?", ""))
	if i := strings.Index(t, "<"); i >= 0 {
		t = t[:i]
	}
	if i := strings.LastIndex(t, "."); i >= 0 {
		t = t[i+1:]
	}
	t = strings.TrimSpace(t)
	if t == "" {
		return false
	}
	primitives := []string{
		"int", "long", "short", "bool", "boolean", "string", "double", "float",
		"decimal", "byte", "char", "object", "var", "dynamic", "datetime", "guid",
		"iactionresult", "httpcontext", "cancellationtoken", "ilogger",
		"iconfiguration", "iservicecollection", "webapplication",
	}
	for _, p := range primitives {
		if strings.EqualFold(t, p) {
			return false
		}
	}
	return t[0] >= 'A' && t[0] <= 'Z'
}

// ---------------------------------------------------------------- Go（Gin / Echo / Fiber）

func (c *fieldCollector) golang(code string) {
	for _, block := range goStructRe.FindAllStringSubmatch(code, -1) {
		for _, line := range strings.Split(block[1], "\n") {
			t := strings.TrimSpace(line)
			if t == "" || strings.HasPrefix(t, "//") {
				continue
			}
			head, tag := t, ""
			if i := strings.IndexByte(t, '`'); i >= 0 {
				head, tag = strings.TrimSpace(t[:i]), t[i:]
			}
			parts := strings.Fields(head)
			if len(parts) < 2 {
				continue
			}
			goName, goType := parts[0], parts[1]
			name := lowerFirst(goName)
			if jm := goJSONTagRe.FindStringSubmatch(tag); len(jm) > 1 {
				if jm[1] == "-" {
					continue
				}
				name = jm[1]
			}
			var required *bool
			switch {
			case strings.Contains(tag, "binding:\"required\""), strings.Contains(tag, "binding:'required'"),
				strings.Contains(tag, "validate:\"required\""), strings.Contains(tag, "validate:'required'"):
				required = boolPtr(true)
			case strings.Contains(tag, "omitempty"):
				required = boolPtr(false)
			}
			c.add(name, goType, "", required)
		}
	}
	bodyVars := map[string]bool{}
	for _, m := range goBindRe.FindAllStringSubmatch(code, -1) {
		bodyVars[m[1]] = true
	}
	for v := range bodyVars {
		c.collectMemberAccess(map[string]bool{v: true}, code)
	}
}

// ---------------------------------------------------------------- Django

func (c *fieldCollector) django(code string) {
	c.requestAccess(code)
	for _, m := range djangoFormRe.FindAllStringSubmatch(code, -1) {
		c.add(m[1], m[2], "", nil)
	}
}

// requestAccess 解析 request.data / request.POST 的 .get 与下标访问。
// 下标访问与无默认值的 .get 视为必填；带默认值的 .get 视为可选。
func (c *fieldCollector) requestAccess(code string) {
	for _, m := range reqGetRe.FindAllStringSubmatch(code, -1) {
		def := ""
		if len(m) > 2 {
			def = strings.TrimSpace(m[2])
		}
		c.add(m[1], "", def, boolPtr(def == ""))
	}
	for _, m := range reqIndexRe.FindAllStringSubmatch(code, -1) {
		c.add(m[1], "", "", boolPtr(true))
	}
}

// collectMemberAccess 把 body 变量的 var.field / var.Field 访问登记为字段；
// 大写开头的成员同时登记首字母小写形式，与原版 C# / Go 处理一致。
func (c *fieldCollector) collectMemberAccess(vars map[string]bool, code string) {
	for v := range vars {
		re := regexp.MustCompile(`\b` + regexp.QuoteMeta(v) + `\.([A-Za-z_][A-Za-z0-9_]*)\b`)
		for _, g := range re.FindAllStringSubmatch(code, -1) {
			field := g[1]
			c.add(field, "", "", nil)
			if len(field) > 1 && field[0] >= 'A' && field[0] <= 'Z' {
				c.add(lowerFirst(field), "", "", nil)
			}
		}
	}
}

// InferBodyFieldsDetailed 按 RouteSnippet.Language 分派 6 组语言专用提取器，
// 输出带真实 Type / Required 的请求体字段。语言未标注时并行运行全部 6 组
// 提取器取并集，保证任何来源都不漏字段。
func InferBodyFieldsDetailed(snippet RouteSnippet) []contract.RequestField {
	c := newFieldCollector()
	code := snippet.Code
	switch strings.ToLower(strings.TrimSpace(snippet.Language)) {
	case "python":
		c.python(code)
		c.django(code)
	case "typescript", "javascript":
		c.nodejs(code)
	case "java":
		c.java(code)
	case "csharp":
		c.csharp(code)
	case "go":
		c.golang(code)
	default:
		c.python(code)
		c.django(code)
		c.nodejs(code)
		c.java(code)
		c.csharp(code)
		c.golang(code)
	}
	for _, name := range templateParams(snippet.Path) {
		delete(c.seen, name)
	}
	out := make([]contract.RequestField, 0, len(c.seen))
	for name, d := range c.seen {
		out = append(out, refineField(name, d))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// InferBodyFields 转发到 InferBodyFieldsDetailed，保持既有调用点不变。
func InferBodyFields(snippet RouteSnippet) []contract.RequestField {
	return InferBodyFieldsDetailed(snippet)
}

package build

import (
	"strings"
	"testing"
)

func TestNormalizeRoutePathVariants(t *testing.T) {
	cases := map[string]string{
		"/users":                      "/users",
		"users":                       "/users",
		"/users/:id":                  "/users/{id}",
		"/users/<int:id>":             "/users/{id}",
		"/users/{id:int}":             "/users/{id}",
		`"orders/"`:                   "/orders/",
		`r"^orders/(?P<pk>[0-9]+)/$"`: "/orders/{pk}/",
		"":                            "/",
	}
	for in, want := range cases {
		if got := normalizeRoutePath(in); got != want {
			t.Errorf("normalizeRoutePath(%q) = %q, 期望 %q", in, got, want)
		}
	}
}

func TestJoinRoutePaths(t *testing.T) {
	cases := []struct{ prefix, path, want string }{
		{"/api/v1", "/users", "/api/v1/users"},
		{"/", "/users", "/users"},
		{"/api/v1/", "orders/", "/api/v1/orders/"},
		{"/api", "/", "/api"},
		{"/api/:tenant", "/users/{id}", "/api/{tenant}/users/{id}"},
	}
	for _, tc := range cases {
		if got := joinRoutePaths(tc.prefix, tc.path); got != tc.want {
			t.Errorf("joinRoutePaths(%q,%q) = %q, 期望 %q", tc.prefix, tc.path, got, tc.want)
		}
	}
}

// TestPathMatches 复刻 Python 版 path_matches 的契约：参数风格可不同，
// 源码声明可省略 controller/router 前缀，但不能把不同资源混为一谈。
func TestPathMatches(t *testing.T) {
	yes := [][2]string{
		{"/users/{id}", "/users/{id}"},
		{"/users/:id", "/users/{id}"},
		{"/orders/", "/orders"},
		{"/users", "/api/v1/users"},
		{"/orders/{pk}", "/api/v1/orders/{id}"},
	}
	for _, c := range yes {
		if !pathMatches(c[0], c[1]) {
			t.Errorf("期望匹配: code=%q target=%q", c[0], c[1])
		}
	}
	no := [][2]string{
		{"/users", "/orders"},
		{"/users/{id}", "/users"},
		{"/admin/users", "/api/v1/orders"},
	}
	for _, c := range no {
		if pathMatches(c[0], c[1]) {
			t.Errorf("不应匹配: code=%q target=%q", c[0], c[1])
		}
	}
}

func TestSplitTopLevelArgsAndCallInner(t *testing.T) {
	inner := callInner(`path("api/v1/", include("shop.urls"), name="shop")`)
	args := splitTopLevelArgs(inner)
	if len(args) != 3 {
		t.Fatalf("顶层参数 = %d, 期望 3: %#v", len(args), args)
	}
	if args[0] != `"api/v1/"` || args[1] != `include("shop.urls")` {
		t.Fatalf("参数切分错误: %#v", args)
	}
}

func TestCollectPrefixesByFramework(t *testing.T) {
	cases := []struct {
		name, source, wantGlobal, wantTarget, wantTargetPath string
	}{
		{"python_decorator", "router = APIRouter(\n    prefix=\"/api/v1\",\n)\n", "", "router", "/api/v1"},
		{"java_spring", "@RestController\n@RequestMapping(\"/api/v2\")\npublic class C {}\n", "/api/v2", "", ""},
		{"aspnet_core", "[Route(\"api/[controller]\")]\npublic class OrdersController {}\n", "/api/orders", "", ""},
		{"nodejs_typescript", "app.use(\"/api\", router);\n", "", "router", "/api"},
		{"go_web", "api := r.Group(\"/api/v3\")\n", "", "api", "/api/v3"},
	}
	for _, tc := range cases {
		got := collectPrefixes(tc.name, newLineView(tc.source))
		if got.global != tc.wantGlobal {
			t.Errorf("%s global = %q, 期望 %q", tc.name, got.global, tc.wantGlobal)
		}
		if tc.wantTarget != "" && got.targets[tc.wantTarget] != tc.wantTargetPath {
			t.Errorf("%s targets[%s] = %q, 期望 %q", tc.name, tc.wantTarget, got.targets[tc.wantTarget], tc.wantTargetPath)
		}
	}
}

func TestPythonBlockCarriesDecoratorsAndBody(t *testing.T) {
	v := newLineView("x = 1\n\n@app.post(\n    \"/users\",\n)\nasync def create():\n    a = 1\n    return a\n\ny = 2\n")
	start, end := pythonBlock(v, 2)
	got := v.span(start, end)
	for _, want := range []string{"@app.post", "async def create", "a = 1", "return a"} {
		if !strings.Contains(got, want) {
			t.Errorf("函数块缺少 %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "x = 1") || strings.Contains(got, "y = 2") {
		t.Errorf("函数块越界:\n%s", got)
	}
	if start+1 != 3 || end+1 != 8 {
		t.Errorf("行范围 = %d-%d, 期望 3-8", start+1, end+1)
	}
}

func TestBraceBlockHandlesMethodAndExpressionBodies(t *testing.T) {
	method := newLineView("@GetMapping(\"/x\")\npublic String list() {\n    return \"ok\";\n}\n")
	start, end := braceBlock(method, 0)
	if start != 0 || end != 3 || !strings.Contains(method.span(start, end), `return "ok"`) {
		t.Fatalf("方法体范围错误 %d-%d:\n%s", start, end, method.span(start, end))
	}
	expression := newLineView("[HttpGet(\"/orders\")]\npublic IActionResult List() => Ok();\n")
	start, end = braceBlock(expression, 0)
	if start != 0 || end != 1 || !strings.Contains(expression.span(start, end), "=> Ok()") {
		t.Fatalf("表达式体范围错误 %d-%d:\n%s", start, end, expression.span(start, end))
	}
}

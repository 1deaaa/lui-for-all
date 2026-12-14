package httpserver

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"lui-for-all/backend/internal/contract"
)

// isDocumentRoute 判定三条免认证文档端点，供 Routes() 注册与 handleSPA 分发共用。
func isDocumentRoute(name string) bool {
	switch name {
	case "api_docs", "api_redoc", "api_openapi_json":
		return true
	default:
		return false
	}
}

// OpenAPIDocument 由 Routes() 的声明动态生成 OpenAPI 3.1 文档。
// 每条路由都带方法、路径、参数、请求体与响应骨架；文档与服务端实际注册的
// 端点出自同一份声明，因此新增端点不会漏进 /openapi.json。
func OpenAPIDocument() (map[string]any, error) {
	paths := map[string]any{}
	for _, route := range Routes() {
		if route.Name == "spa_root" || route.Name == "spa_fallback" {
			// SPA 回退是通配前端路由，OpenAPI 没有对应的 API 操作语义。
			continue
		}
		path := openAPIPath(route.Pattern)
		ops, ok := paths[path].(map[string]any)
		if !ok {
			ops = map[string]any{}
			paths[path] = ops
		}
		ops[strings.ToLower(route.Method)] = openAPIOperation(route)
	}
	doc := map[string]any{
		"openapi":           "3.1.0",
		"jsonSchemaDialect": "https://json-schema.org/draft/2020-12/schema",
		"info": map[string]any{
			"title":       "LUI-for-All HTTP API",
			"version":     "0.1.0",
			"description": "由 Go 服务端 Routes() 声明自动生成的完整端点清单，覆盖认证、项目发现、审计、审批、设置、LLM 管理、对话与 SSE 兼容入口。",
		},
		"servers": []any{
			map[string]any{"url": "/", "description": "当前 LUI-for-All 服务"},
		},
		"tags":  apiDocTags(),
		"paths": paths,
		"components": map[string]any{
			"securitySchemes": map[string]any{
				"bearerAuth": map[string]any{
					"type": "http", "scheme": "bearer", "bearerFormat": "JWT",
					"description": "管理端 JWT；同时支持以 ?token= 查询参数传递",
				},
			},
			"schemas": map[string]any{
				"ErrorResponse": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"error":  map[string]any{"type": "string"},
						"detail": map[string]any{"type": "string"},
					},
				},
				"PageResult": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"total": map[string]any{"type": "integer", "description": "过滤后的记录总数"},
					},
				},
			},
		},
	}
	// 先完整序列化一次，确保文档里的每个字段都能被契约 JSON 编码器接受。
	if _, err := contract.Marshal(doc); err != nil {
		return nil, fmt.Errorf("生成 OpenAPI 文档失败: %w", err)
	}
	return doc, nil
}

// openAPIPath 把 Go 1.27 ServeMux 的 {name...} 通配写法转成 OpenAPI 的 {name}。
func openAPIPath(pattern string) string {
	var b strings.Builder
	for i := 0; i < len(pattern); {
		if pattern[i] == '{' {
			if end := strings.IndexByte(pattern[i:], '}'); end >= 0 {
				name := strings.TrimSuffix(pattern[i+1:i+end], "...")
				b.WriteString("{" + name + "}")
				i += end + 1
				continue
			}
		}
		b.WriteByte(pattern[i])
		i++
	}
	return b.String()
}

// pathParameters 提取路径里的全部参数名，用于生成 path 参数骨架。
func pathParameters(pattern string) []string {
	out := make([]string, 0, 2)
	for i := 0; i < len(pattern); {
		if pattern[i] == '{' {
			if end := strings.IndexByte(pattern[i:], '}'); end >= 0 {
				out = append(out, strings.TrimSuffix(pattern[i+1:i+end], "..."))
				i += end + 1
				continue
			}
		}
		i++
	}
	return out
}

func openAPIOperation(route Route) map[string]any {
	op := map[string]any{
		"operationId": route.Name,
		"summary":     route.Method + " " + route.Pattern + "（" + route.Name + "）",
		"tags":        []any{apiDocTagOf(route)},
		"parameters":  openAPIParameters(route),
		"responses":   openAPIResponses(route),
	}
	if route.Auth != "none" {
		op["security"] = []any{map[string]any{"bearerAuth": []any{}}}
	}
	switch route.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
		op["requestBody"] = map[string]any{
			"required": false,
			"content": map[string]any{
				"application/json": map[string]any{
					"schema": map[string]any{
						"type":                 "object",
						"additionalProperties": true,
						"description":          "端点专属字段，完整模型见 API_REFERENCE.md",
					},
				},
			},
		}
	}
	return op
}

func openAPIParameters(route Route) []any {
	params := make([]any, 0, 8)
	for _, name := range pathParameters(route.Pattern) {
		params = append(params, map[string]any{
			"name": name, "in": "path", "required": true,
			"description": "路径参数 " + name,
			"schema":      map[string]any{"type": "string"},
		})
	}
	params = append(params, map[string]any{
		"name": "X-Trace-ID", "in": "header", "required": false,
		"description": "链路追踪标识，由服务端写入每条请求日志",
		"schema":      map[string]any{"type": "string"},
	})
	if route.Method == http.MethodGet {
		params = append(params,
			queryParameter("limit", "单页条数，默认 50，最大 100", "integer"),
			queryParameter("offset", "分页偏移，默认 0", "integer"),
		)
	}
	if isAuditListRoute(route) {
		params = append(params,
			queryParameter("project_id", "按项目 ID 过滤", "string"),
			queryParameter("session_id", "按会话 ID 过滤", "string"),
			queryParameter("status", "按状态过滤", "string"),
			queryParameter("keyword", "对路径、ID 与记录内容做模糊匹配", "string"),
			queryParameter("task_run_id", "按任务运行 ID 过滤", "string"),
			queryParameter("action", "按策略动作过滤", "string"),
		)
	}
	return params
}

func queryParameter(name, description, schemaType string) map[string]any {
	return map[string]any{
		"name": name, "in": "query", "required": false,
		"description": description,
		"schema":      map[string]any{"type": schemaType},
	}
}

// isAuditListRoute 判定需要完整过滤参数骨架的审计列表端点。
func isAuditListRoute(route Route) bool {
	if route.Method != http.MethodGet || !strings.HasPrefix(route.Pattern, "/api/audit/") {
		return false
	}
	return !strings.Contains(route.Pattern, "{")
}

func openAPIResponses(route Route) map[string]any {
	success := responseObject("请求成功", "application/json", "object")
	if isSSERoute(route) {
		success = responseObject("SSE 事件流", "text/event-stream", "string")
	}
	responses := map[string]any{
		"200": success,
		"400": responseObject("请求参数或业务校验失败", "application/json", "object"),
		"404": responseObject("资源不存在", "application/json", "object"),
		"500": responseObject("服务端内部错误", "application/json", "object"),
	}
	if route.Auth != "none" {
		responses["401"] = responseObject("缺少或无效的认证令牌", "application/json", "object")
		responses["403"] = responseObject("终端用户令牌不允许写操作", "application/json", "object")
	}
	return responses
}

func responseObject(description, mediaType, schemaType string) map[string]any {
	return map[string]any{
		"description": description,
		"content": map[string]any{
			mediaType: map[string]any{
				"schema": map[string]any{"type": schemaType},
			},
		},
	}
}

// isSSERoute 判定返回持续事件流而非单个 JSON 对象的端点。
func isSSERoute(route Route) bool {
	switch route.Name {
	case "chat_stream", "chat_resume", "sessions_events_stream", "llm_speed_test":
		return true
	default:
		return false
	}
}

func apiDocTagOf(route Route) string {
	switch {
	case route.Pattern == "/health":
		return "系统"
	case isDocumentRoute(route.Name):
		return "文档"
	case strings.HasPrefix(route.Pattern, "/api/auth/"):
		return "认证"
	case strings.HasPrefix(route.Pattern, "/api/projects"):
		return "项目管理"
	case strings.HasPrefix(route.Pattern, "/api/audit/"):
		return "审计查询"
	case strings.HasPrefix(route.Pattern, "/api/approvals"):
		return "审批管理"
	case strings.HasPrefix(route.Pattern, "/api/settings"):
		return "系统设置"
	case strings.HasPrefix(route.Pattern, "/api/llm-status"):
		return "LLM 模型管理"
	case strings.HasPrefix(route.Pattern, "/api/chat"):
		return "对话与 SSE"
	case strings.HasPrefix(route.Pattern, "/api/sessions"):
		return "兼容会话"
	default:
		return "通用"
	}
}

func apiDocTags() []any {
	names := []struct{ name, description string }{
		{"系统", "健康检查与运行态探针"},
		{"文档", "OpenAPI 规范与交互式接口页面"},
		{"认证", "管理端与终端用户登录、令牌签发"},
		{"项目管理", "项目导入、源码目录校验、能力发现与契约发布"},
		{"审计查询", "任务运行、HTTP 执行、策略判定与模型调用记录查询"},
		{"审批管理", "审批单查询与决策"},
		{"系统设置", "运行时设置读写"},
		{"LLM 模型管理", "平台、模型、用量与密钥管理"},
		{"对话与 SSE", "对话流、任务事件与执行记录"},
		{"兼容会话", "旧版会话入口"},
		{"通用", "其它端点"},
	}
	out := make([]any, 0, len(names))
	for _, n := range names {
		out = append(out, map[string]any{"name": n.name, "description": n.description})
	}
	return out
}

// serveOpenAPIJSON 输出动态生成的 OpenAPI 3.1 文档。
func (s *Server) serveOpenAPIJSON(w http.ResponseWriter, r *http.Request) {
	doc, err := OpenAPIDocument()
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

// serveDocs 返回 Swagger 风格的交互式接口页面。
func (s *Server) serveDocs(w http.ResponseWriter, r *http.Request) {
	s.writeDocsPage(w, "theme-swagger", "LUI-for-All · Swagger 风格接口文档")
}

// serveRedoc 返回 Redoc 风格的交互式接口页面。
func (s *Server) serveRedoc(w http.ResponseWriter, r *http.Request) {
	s.writeDocsPage(w, "theme-redoc", "LUI-for-All · Redoc 风格接口文档")
}

func (s *Server) writeDocsPage(w http.ResponseWriter, theme, title string) {
	page := docsPageTemplate
	page = strings.ReplaceAll(page, "%%TITLE%%", title)
	page = strings.ReplaceAll(page, "%%THEME%%", theme)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if _, err := io.WriteString(w, page); err != nil {
		s.Logger.Warn("写入文档页面失败", "error", err, "title", title)
	}
}

// docsPageTemplate 是自包含的交互式接口页面：不依赖任何外部 CDN，
// 浏览器直接 fetch /openapi.json，按标签分组渲染每条路由的参数与响应骨架，
// 并可填写路径参数发起真实请求查看返回内容。
const docsPageTemplate = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>%%TITLE%%</title>
<style>
:root{--bg:#fafafa;--panel:#fff;--ink:#3b4151;--muted:#6b7280;--line:#e5e7eb;--accent:#85ea2d;--get:#61affe;--post:#49cc90;--put:#fca130;--patch:#50e3c2;--delete:#f93e3e}
body.theme-redoc{--bg:#0f172a;--panel:#111c31;--ink:#e2e8f0;--muted:#94a3b8;--line:#26354f;--accent:#f59e0b}
*{box-sizing:border-box}
body{margin:0;font:14px/1.6 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,"Helvetica Neue",Arial,"Microsoft YaHei",sans-serif;background:var(--bg);color:var(--ink)}
header{position:sticky;top:0;z-index:3;background:var(--panel);border-bottom:1px solid var(--line);padding:14px 22px;display:flex;gap:14px;align-items:center;flex-wrap:wrap}
header h1{font-size:17px;margin:0;flex:1;min-width:220px}
header a{color:var(--muted);text-decoration:none;font-size:13px}
header a:hover{color:var(--ink)}
input#q,select#m{padding:7px 10px;border:1px solid var(--line);border-radius:6px;background:var(--bg);color:var(--ink);min-width:170px}
main{max-width:1180px;margin:0 auto;padding:20px}
.group{margin-bottom:22px}
.group h2{font-size:15px;border-bottom:1px solid var(--line);padding-bottom:8px;margin:0 0 12px}
.op{border:1px solid var(--line);border-radius:8px;background:var(--panel);margin-bottom:8px;overflow:hidden}
.op summary{cursor:pointer;padding:10px 14px;display:flex;gap:12px;align-items:center;list-style:none}
.op summary::-webkit-details-marker{display:none}
.badge{font-weight:700;color:#fff;border-radius:4px;padding:2px 9px;font-size:11px;min-width:64px;text-align:center;text-transform:uppercase}
.badge.get{background:var(--get)}.badge.post{background:var(--post)}.badge.put{background:var(--put)}.badge.patch{background:var(--patch)}.badge.delete{background:var(--delete)}
.path{font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:13px;word-break:break-all}
.opid{color:var(--muted);font-size:12px;margin-left:auto}
.detail{border-top:1px solid var(--line);padding:12px 16px}
.detail h3{font-size:13px;margin:12px 0 6px;color:var(--muted)}
table{width:100%;border-collapse:collapse;font-size:12px}
th,td{text-align:left;padding:5px 8px;border-bottom:1px solid var(--line);vertical-align:top}
code{font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;background:var(--bg);padding:1px 5px;border-radius:4px}
button{padding:6px 12px;border:0;border-radius:6px;background:var(--accent);color:#101828;font-weight:600;cursor:pointer}
pre{background:var(--bg);border:1px solid var(--line);border-radius:6px;padding:10px;max-height:280px;overflow:auto;font-size:12px;white-space:pre-wrap}
.empty{padding:30px;text-align:center;color:var(--muted)}
.err{color:#f93e3e}
.note{font-size:12px;color:var(--muted)}
.inp{padding:4px 7px;border:1px solid var(--line);border-radius:4px;background:var(--bg);color:var(--ink);min-width:110px}
</style>
</head>
<body class="%%THEME%%">
<header>
  <h1>%%TITLE%%</h1>
  <a href="/openapi.json" target="_blank">openapi.json</a>
  <a href="/docs">/docs</a>
  <a href="/redoc">/redoc</a>
  <input id="q" type="search" placeholder="搜索路径 / operationId / 描述">
  <select id="m">
    <option value="ALL">全部方法</option>
    <option value="GET">GET</option>
    <option value="POST">POST</option>
    <option value="PUT">PUT</option>
    <option value="PATCH">PATCH</option>
    <option value="DELETE">DELETE</option>
  </select>
</header>
<main>
  <p class="note">规范来源：<code>GET /openapi.json</code>。本页在浏览器内直接加载并渲染该文档，端点可展开查看参数与响应骨架，并可发起真实请求。</p>
  <div id="root"><div class="empty">正在加载 /openapi.json …</div></div>
</main>
<script>
var root=document.getElementById('root');
var q=document.getElementById('q');
var m=document.getElementById('m');
var spec=null;
var opSeq=0;
var AMP=String.fromCharCode(38);function esc(s){return String(s==null?'':s).replace(/&/g,AMP+'amp;').replace(/</g,AMP+'lt;').replace(/>/g,AMP+'gt;').replace(/"/g,AMP+'quot;').replace(/'/g,AMP+'#39;');}
async function load(){
  try{
    var res=await fetch('/openapi.json',{headers:{Accept:'application/json'}});
    if(!res.ok){throw new Error('HTTP '+res.status);}
    spec=await res.json();
    render();
  }catch(e){
    root.innerHTML='<div class="empty err">加载 /openapi.json 失败：'+esc(e.message)+'</div>';
  }
}
function methodClass(x){return {'get':'get','post':'post','put':'put','patch':'patch','delete':'delete','head':'get','options':'get'}[x]||'get';}
function groups(){
  var out={};
  var paths=(spec&&spec.paths)||{};
  Object.keys(paths).sort().forEach(function(p){
    Object.keys(paths[p]||{}).forEach(function(method){
      var op=paths[p][method]||{};
      if(m.value!=='ALL'&&method.toUpperCase()!==m.value){return;}
      var hay=(p+' '+(op.operationId||'')+' '+(op.summary||'')+' '+JSON.stringify(op.tags||[])).toLowerCase();
      if(q.value&&!hay.includes(q.value.toLowerCase())){return;}
      var tag=(op.tags&&op.tags[0])||'其它';
      (out[tag]=out[tag]||[]).push({p:p,method:method,op:op});
    });
  });
  return out;
}
function paramsTable(op){
  var ps=op.parameters||[];
  if(!ps.length){return '<p class="note">无参数</p>';}
  return '<table><tr><th>名称</th><th>位置</th><th>必填</th><th>类型</th><th>说明</th></tr>'+
    ps.map(function(x){return '<tr><td><code>'+esc(x.name)+'</code></td><td>'+esc(x.in)+'</td><td>'+(x.required?'是':'否')+'</td><td>'+esc((x.schema||{}).type||'string')+'</td><td>'+esc(x.description||'')+'</td></tr>';}).join('')+'</table>';
}
function responsesTable(op){
  var rs=op.responses||{};
  return '<table><tr><th>状态码</th><th>说明</th><th>响应类型</th></tr>'+
    Object.keys(rs).sort().map(function(code){var r=rs[code]||{};var ct=Object.keys(r.content||{})[0]||'—';return '<tr><td><code>'+esc(code)+'</code></td><td>'+esc(r.description||'')+'</td><td>'+esc(ct)+'</td></tr>';}).join('')+'</table>';
}
function bodyText(op){
  var rb=op.requestBody;
  if(!rb){return '';}
  var schema=(((rb.content||{})['application/json']||{}).schema)||{};
  return '<h3>请求体</h3><p class="note">'+esc(rb.required?'必填':'可选')+' · '+esc(JSON.stringify(schema))+'</p>';
}
function opHtml(tag,i,x){
  var cls=methodClass(x.method);
  var id='op-'+(++opSeq);
  var pathParams=(x.op.parameters||[]).filter(function(p){return p.in==='path';});
  var fields=pathParams.map(function(p){return '<label class="note">'+esc(p.name)+' <input class="inp" data-param="'+esc(p.name)+'" value="1"></label>';}).join(' ');
  return '<details class="op" id="'+id+'"><summary><span class="badge '+cls+'">'+esc(x.method)+'</span><span class="path">'+esc(x.p)+'</span><span class="opid">'+esc(x.op.operationId||'')+'</span></summary>'+
    '<div class="detail"><p class="note">'+esc(x.op.summary||'')+'</p>'+
    '<h3>参数</h3>'+paramsTable(x.op)+bodyText(x.op)+
    '<h3>响应骨架</h3>'+responsesTable(x.op)+
    '<h3>发起请求</h3><p>'+fields+' <button data-try="'+id+'">试一试</button></p>'+
    '<pre id="result-'+id+'">尚未发起请求</pre></div></details>';
}
function render(){
  if(!spec){root.innerHTML='<div class="empty err">规范为空</div>';return;}
  opSeq=0;
  var gs=groups();
  var tags=Object.keys(gs).sort();
  if(!tags.length){root.innerHTML='<div class="empty">没有匹配「'+esc(q.value)+'」的端点</div>';return;}
  root.innerHTML=tags.map(function(tag){return '<section class="group"><h2>'+esc(tag)+' · '+gs[tag].length+' 个操作</h2>'+gs[tag].map(function(x,i){return opHtml(tag,i,x);}).join('')+'</section>';}).join('');
  root.querySelectorAll('[data-try]').forEach(function(btn){btn.addEventListener('click',function(){tryIt(btn.getAttribute('data-try'));});});
}
async function tryIt(id){
  var box=document.getElementById(id);
  var out=document.getElementById('result-'+id);
  var url=box.querySelector('summary .path').textContent;
  box.querySelectorAll('[data-param]').forEach(function(inp){url=url.replace('{'+inp.getAttribute('data-param')+'}',encodeURIComponent(inp.value));});
  var method=box.querySelector('.badge').textContent.trim().toUpperCase();
  out.textContent='请求中：'+method+' '+url;
  try{
    var res=await fetch(url,{method:method,headers:{'Content-Type':'application/json','Accept':'application/json, text/event-stream'},body:(method==='POST'||method==='PUT'||method==='PATCH')?'{}':undefined});
    var text=await res.text();
    out.textContent=method+' '+url+'\nHTTP '+res.status+'\n'+(text.slice(0,4000)||'(空响应)');
  }catch(e){out.textContent='请求失败：'+e.message;}
}
q.addEventListener('input',render);
m.addEventListener('change',render);
load();
</script>
</body>
</html>
`

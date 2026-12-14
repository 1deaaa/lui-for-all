package build

import (
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"
	"time"

	"lui-for-all/backend/internal/contract"
)

type openAPIDoc struct {
	OpenAPI string `json:"openapi"`
	Swagger string `json:"swagger"`
	Info    struct {
		Title   string `json:"title"`
		Version string `json:"version"`
	} `json:"info"`
	Paths      map[string]map[string]any `json:"paths"`
	Components struct {
		Parameters    map[string]any `json:"parameters"`
		Schemas       map[string]any `json:"schemas"`
		RequestBodies map[string]any `json:"requestBodies"`
		Responses     map[string]any `json:"responses"`
	} `json:"components"`
	Definitions map[string]any `json:"definitions"` // Swagger 2.0 兼容
}

var httpMethods = map[string]bool{
	"get": true, "post": true, "put": true, "patch": true,
	"delete": true, "head": true, "options": true,
}

var bodyContentTypes = []string{
	"application/json", "application/x-www-form-urlencoded", "multipart/form-data",
}

var typeHints = map[string]string{
	"integer": "int", "number": "float", "boolean": "bool",
	"array": "list", "object": "dict", "string": "str",
}

// IngestOpenAPI 从 OpenAPI 3.x / Swagger 2.0 文档生成完整 RouteMap。
// 完整保留参数、请求体字段、响应规格、security 与 deprecated 标志；
// 支持 $ref 末段解析、局部字段覆盖、组合 schema 与 path_item/operation 参数合并。
func IngestOpenAPI(raw []byte, projectID, baseURL, fingerprint string, now time.Time) (contract.RouteMap, error) {
	var doc openAPIDoc
	if err := contract.Unmarshal(raw, &doc); err != nil {
		return contract.RouteMap{}, fmt.Errorf("解析 OpenAPI 失败: %w", err)
	}
	if len(doc.Paths) == 0 {
		return contract.RouteMap{}, fmt.Errorf("OpenAPI 文档没有 paths")
	}
	schemas := doc.Components.Schemas
	if len(schemas) == 0 && len(doc.Definitions) > 0 {
		schemas = doc.Definitions // Swagger 2.0
	}
	paths := sortedKeys(doc.Paths)
	var routes []contract.RouteInfo
	for _, path := range paths {
		pathItem := doc.Paths[path]
		for _, method := range sortedKeysAny(pathItem) {
			lower := strings.ToLower(method)
			if !httpMethods[lower] {
				continue
			}
			op, ok := pathItem[method].(map[string]any)
			if !ok {
				continue
			}
			params := mergeParameters(pathItem["parameters"], op["parameters"], doc.Components.Parameters, path)
			bodyFields, bodyRef := parseRequestFields(op, doc.Components.RequestBodies, schemas)
			responses, streaming := parseResponses(op, schemas)
			security := parseSecurity(op)
			route := contract.RouteInfo{
				RouteID:             contract.NewRouteID(method, path),
				Method:              strings.ToUpper(method),
				Path:                path,
				OperationID:         asString(op["operationId"]),
				Summary:             asString(op["summary"]),
				Description:         asString(op["description"]),
				Parameters:          params,
				RequestBodyFields:   bodyFields,
				RequestBodyRef:      bodyRef,
				Responses:           responses,
				ResponseIsStreaming: streaming,
				Deprecated:          asBool(op["deprecated"]),
				Security:            security,
				Tags:                parseTags(op),
				EvidenceRefs: []contract.EvidenceRef{{
					Type: "openapi", Source: asString(doc.Info.Title) + ":" + method + " " + path, Confidence: 0.95,
				}},
			}
			routes = append(routes, route)
		}
	}
	if len(routes) == 0 {
		return contract.RouteMap{}, fmt.Errorf("OpenAPI 文档没有可识别的 HTTP 操作")
	}
	payload := struct {
		BaseURL string               `json:"base_url"`
		Routes  []contract.RouteInfo `json:"routes"`
		Schemas map[string]any       `json:"schemas"`
	}{baseURL, routes, schemas}
	version, err := contract.ComputeVersion("route_map", fingerprint, payload, 0.95, now)
	if err != nil {
		return contract.RouteMap{}, err
	}
	specVersion := doc.Info.Version
	if specVersion == "" {
		specVersion = "1.0.0"
	}
	return contract.RouteMap{
		Version: version, ProjectID: projectID, BaseURL: baseURL,
		Source: "openapi", SourceFingerprint: fingerprint,
		Routes: routes, Schemas: schemas,
		EvidenceRefs: []contract.EvidenceRef{{Type: "openapi", Source: doc.Info.Title, Confidence: 0.95}},
		DiscoveredAt: now.UTC(), BuildStatus: contract.BuildBuilding, Confidence: 0.95,
		PolicyMetadata: map[string]any{
			"execution_matrix": "唯一服务端实现", "source": "openapi",
			"spec_version": specVersion, "spec_flavor": specFlavor(&doc),
		},
	}, nil
}

func specFlavor(doc *openAPIDoc) string {
	if doc.Swagger != "" {
		return "swagger-2.0"
	}
	return "openapi-3.x"
}

// mergeParameters 合并 path_item 与 operation 参数，按 (name,in) 去重且 operation 覆盖；
// path 参数强制 required=true（复刻 openapi_ingestor 的补漏逻辑）。
func mergeParameters(pathLevel, opLevel any, componentParams map[string]any, path string) []contract.Parameter {
	merged := map[string]contract.Parameter{}
	order := []string{}
	appendParams := func(raw any) {
		list, _ := raw.([]any)
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			m = resolveRefMap(m, componentParams)
			name, in := asString(m["name"]), asString(m["in"])
			if name == "" || in == "" {
				continue
			}
			key := name + "\x00" + in
			if _, exists := merged[key]; !exists {
				order = append(order, key)
			}
			merged[key] = toParameter(m, name, in)
		}
	}
	appendParams(pathLevel)
	appendParams(opLevel)
	// 路径模板中出现但未声明的参数也要补上
	for _, name := range templateParams(path) {
		key := name + "\x00path"
		if _, exists := merged[key]; !exists {
			order = append(order, key)
			merged[key] = contract.Parameter{Name: name, In: "path", Type: "str", Required: true}
		}
	}
	out := make([]contract.Parameter, 0, len(order))
	for _, key := range order {
		p := merged[key]
		if p.In == "path" {
			p.Required = true
		}
		if p.Type == "" {
			p.Type = "str"
		}
		out = append(out, p)
	}
	return out
}

func toParameter(m map[string]any, name, in string) contract.Parameter {
	schema, _ := m["schema"].(map[string]any)
	if ref, ok := schema["$ref"].(string); ok {
		schema = map[string]any{"$ref": ref}
	}
	desc := asString(m["description"])
	if desc == "" && schema != nil {
		desc = asString(schema["description"])
	}
	var example any
	if v, ok := m["example"]; ok {
		example = v
	} else if schema != nil {
		example = schema["example"]
	}
	return contract.Parameter{
		Name: name, In: normalizeIn(in), Type: schemaTypeHint(schema),
		Required: asBool(m["required"]), Default: schema["default"],
		Description: desc, Example: example,
	}
}

func normalizeIn(in string) string {
	switch strings.ToLower(in) {
	case "path":
		return "path"
	case "header":
		return "header"
	case "cookie":
		return "cookie"
	case "body":
		return "body"
	default:
		return "query"
	}
}

func schemaTypeHint(schema map[string]any) string {
	if schema == nil {
		return "str"
	}
	if ref, ok := schema["$ref"].(string); ok && ref != "" {
		return "dict"
	}
	if t := asString(schema["type"]); t != "" {
		if hint, ok := typeHints[t]; ok {
			return hint
		}
		return t
	}
	for _, key := range []string{"anyOf", "oneOf", "allOf"} {
		if list, ok := schema[key].([]any); ok {
			for _, item := range list {
				if nested, ok := item.(map[string]any); ok {
					if hint := schemaTypeHint(nested); hint != "str" {
						return hint
					}
				}
			}
		}
	}
	return "str"
}

func parseRequestFields(op map[string]any, componentBodies, schemas map[string]any) ([]contract.RequestField, string) {
	body := resolveRefMap(asMap(op["requestBody"]), componentBodies)
	content := asMap(body["content"])
	var schema map[string]any
	ref := ""
	// 对齐 Python startswith 匹配：application/json; charset=utf-8 也必须命中。
	for key, item := range content {
		base := strings.ToLower(strings.TrimSpace(strings.SplitN(key+";", ";", 2)[0]))
		matched := false
		for _, ct := range bodyContentTypes {
			if base == ct {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		if m, ok := item.(map[string]any); ok {
			schema = asMap(m["schema"])
			break
		}
	}
	if schema == nil {
		return []contract.RequestField{}, ""
	}
	if r, ok := schema["$ref"].(string); ok {
		ref = refName(r)
		schema = resolveSchemaRef(r, schemas)
	}
	schema = expandComposedSchema(schema, schemas)
	properties := asMap(schema["properties"])
	required := map[string]bool{}
	if list, ok := schema["required"].([]any); ok {
		for _, item := range list {
			required[asString(item)] = true
		}
	}
	out := make([]contract.RequestField, 0, len(properties))
	for _, name := range sortedKeys(properties) {
		prop := asMap(properties[name])
		out = append(out, contract.RequestField{
			Name: name, Type: schemaTypeHint(prop), Required: required[name],
			Description: asString(prop["description"]), Example: prop["example"],
		})
	}
	return out, ref
}

// expandComposedSchema 合并 allOf/oneOf/anyOf 的 properties 与 required。
func expandComposedSchema(schema map[string]any, schemas map[string]any) map[string]any {
	if schema == nil {
		return map[string]any{}
	}
	props := asMap(schema["properties"])
	merged := map[string]any{}
	maps.Copy(merged, props)
	required := map[string]bool{}
	if list, ok := schema["required"].([]any); ok {
		for _, item := range list {
			required[asString(item)] = true
		}
	}
	for _, key := range []string{"allOf", "oneOf", "anyOf"} {
		list, _ := schema[key].([]any)
		for _, item := range list {
			part, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if r, ok := part["$ref"].(string); ok {
				part = resolveSchemaRef(r, schemas)
			}
			for k, v := range asMap(part["properties"]) {
				if _, exists := merged[k]; !exists {
					merged[k] = v
				}
			}
			if rl, ok := part["required"].([]any); ok {
				for _, x := range rl {
					required[asString(x)] = true
				}
			}
		}
	}
	out := map[string]any{"properties": merged}
	req := make([]any, 0, len(required))
	for k := range required {
		req = append(req, k)
	}
	sort.Slice(req, func(i, j int) bool { return asString(req[i]) < asString(req[j]) })
	out["required"] = req
	return out
}

func parseResponses(op map[string]any, schemas map[string]any) ([]contract.ResponseSpec, bool) {
	responses := asMap(op["responses"])
	streaming := false
	out := make([]contract.ResponseSpec, 0, len(responses))
	for _, key := range sortedKeys(responses) {
		item := asMap(responses[key])
		code, err := strconv.Atoi(key)
		if err != nil {
			code = 0
		}
		content := asMap(item["content"])
		schemaRef := ""
		var schema map[string]any
		for ct, raw := range content {
			if ct == "text/event-stream" {
				streaming = true
			}
			if ct != "application/json" {
				continue
			}
			candidate := asMap(asMap(raw)["schema"])
			if r, ok := candidate["$ref"].(string); ok {
				schemaRef = refName(r)
				candidate = resolveSchemaRef(r, schemas)
			}
			schema = candidate
		}
		out = append(out, contract.ResponseSpec{
			StatusCode: code, Description: asString(item["description"]),
			Schema: schema, SchemaRef: schemaRef, IsStreaming: streaming,
		})
	}
	return out, streaming
}

func parseSecurity(op map[string]any) []map[string][]string {
	list, _ := op["security"].([]any)
	out := make([]map[string][]string, 0, len(list))
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		entry := map[string][]string{}
		for k, v := range m {
			scopes, _ := v.([]any)
			parts := make([]string, 0, len(scopes))
			for _, s := range scopes {
				parts = append(parts, asString(s))
			}
			entry[k] = parts
		}
		out = append(out, entry)
	}
	return out
}

func parseTags(op map[string]any) []string {
	list, _ := op["tags"].([]any)
	out := []string{}
	for _, item := range list {
		out = append(out, asString(item))
	}
	return out
}

func resolveRefMap(m map[string]any, container map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	ref, ok := m["$ref"].(string)
	if !ok {
		return m
	}
	base, ok := lookupRef(ref, container).(map[string]any)
	if !ok {
		return m
	}
	resolved := map[string]any{}
	maps.Copy(resolved, base)
	for k, v := range m {
		if k != "$ref" {
			resolved[k] = v // 局部字段覆盖引用对象
		}
	}
	return resolved
}

func resolveSchemaRef(ref string, schemas map[string]any) map[string]any {
	if resolved, ok := lookupRef(ref, schemas).(map[string]any); ok {
		return resolved
	}
	return map[string]any{}
}

func lookupRef(ref string, container map[string]any) any {
	parts := strings.Split(ref, "/")
	if len(parts) == 0 || container == nil {
		return nil
	}
	return container[parts[len(parts)-1]]
}

func refName(ref string) string {
	parts := strings.Split(ref, "/")
	return parts[len(parts)-1]
}

func templateParams(path string) []string {
	out := []string{}
	for part := range strings.SplitSeq(path, "/") {
		if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
			out = append(out, strings.TrimSuffix(strings.TrimPrefix(part, "{"), "}"))
		}
	}
	return out
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedKeysAny(m map[string]any) []string { return sortedKeys(m) }

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func asBool(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	return false
}

package httpserver_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// 前端 RouteMapDrawer 的权限下拉框会 PATCH 这个端点，并读取 capabilities 响应里的
// permission_level。Go 版早期用 409「契约不可变」硬拒，且响应只给 permission，
// 导致该页面完全不可用。

func capabilityList(t *testing.T, h *harness) []map[string]any {
	t.Helper()
	status, body := h.do(t, http.MethodGet, "/api/projects/p1/capabilities", nil, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("读取能力列表失败: %d %s", status, body)
	}
	var out struct {
		Capabilities []map[string]any `json:"capabilities"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("解析能力列表失败: %v (%s)", err, body)
	}
	if len(out.Capabilities) == 0 {
		t.Fatalf("已发布契约不应产生空能力列表: %s", body)
	}
	return out.Capabilities
}

func TestCapabilityPermissionPatchRoundTrip(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	caps := capabilityList(t, h)
	if _, ok := caps[0]["permission_level"]; !ok {
		t.Fatalf("能力响应缺少前端读取的 permission_level: %+v", caps[0])
	}
	id, _ := caps[0]["capability_id"].(string)
	if id == "" {
		t.Fatalf("能力缺少 capability_id: %+v", caps[0])
	}

	for want, sent := range map[string]string{"admin": "admin", "none": "none", "operator": "operator"} {
		status, body := h.do(t, http.MethodPatch, "/api/projects/p1/capabilities/"+id,
			map[string]any{"permission_level": sent}, h.adminTok)
		if status != http.StatusOK || !strings.Contains(body, `"status":"updated"`) {
			t.Fatalf("修改权限 %q 失败: %d %s", sent, status, body)
		}
		got := capabilityList(t, h)
		for _, c := range got {
			if c["capability_id"] == id {
				if c["permission_level"] != want {
					t.Fatalf("权限未回读: 期望 %q，实得 %v", want, c["permission_level"])
				}
				break
			}
		}
	}
}

func TestCapabilityPermissionPatchErrors(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	caps := capabilityList(t, h)
	id, _ := caps[0]["capability_id"].(string)

	status, _ := h.do(t, http.MethodPatch, "/api/projects/p1/capabilities/not-exist",
		map[string]any{"permission_level": "admin"}, h.adminTok)
	if status != http.StatusNotFound {
		t.Fatalf("不存在的应返回 404，实得 %d", status)
	}
	status, _ = h.do(t, http.MethodPatch, "/api/projects/p1/capabilities/"+id,
		map[string]any{"permission_level": " "}, h.adminTok)
	if status != http.StatusBadRequest {
		t.Fatalf("空权限应返回 400，实得 %d", status)
	}
	// 契约文档把 permission_level 标为可选：缺省时是 no-op，不能报错。
	status, body := h.do(t, http.MethodPatch, "/api/projects/p1/capabilities/"+id,
		map[string]any{}, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("省略 permission_level 应视为 no-op: %d %s", status, body)
	}
}

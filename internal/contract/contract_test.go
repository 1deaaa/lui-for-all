package contract_test

import (
	"strings"
	"testing"
	"time"

	"lui-for-all/backend/internal/contract"
)

func TestCanonicalJSONIsKeyOrderIndependent(t *testing.T) {
	a := map[string]any{"b": 2, "a": map[string]any{"y": "v", "x": 1}}
	b := map[string]any{"a": map[string]any{"x": 1, "y": "v"}, "b": 2}
	ca, err := contract.CanonicalJSON(a)
	if err != nil {
		t.Fatal(err)
	}
	cb, err := contract.CanonicalJSON(b)
	if err != nil {
		t.Fatal(err)
	}
	if string(ca) != string(cb) {
		t.Fatalf("规范化 JSON 不稳定:\n%s\n%s", ca, cb)
	}
	if string(ca) != `{"a":{"x":1,"y":"v"},"b":2}` {
		t.Fatalf("规范化结果异常: %s", ca)
	}
}

func TestComputeVersionStableHashUniqueID(t *testing.T) {
	now := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	payload := map[string]any{"routes": []string{"GET:/a", "POST:/b"}}
	v1, err := contract.ComputeVersion("route_map", "fp-1", payload, 0.9, now)
	if err != nil {
		t.Fatal(err)
	}
	v2, err := contract.ComputeVersion("route_map", "fp-1", payload, 0.9, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if v1.Hash != v2.Hash {
		t.Fatalf("同一来源同一内容重建后哈希应稳定: %s != %s", v1.Hash, v2.Hash)
	}
	if v1.ID == v2.ID {
		t.Fatal("版本 ID 必须全局唯一，不可复用")
	}
	v3, err := contract.ComputeVersion("route_map", "fp-2", payload, 0.9, now)
	if err != nil {
		t.Fatal(err)
	}
	if v3.Hash == v1.Hash {
		t.Fatal("来源变化必须产生新哈希")
	}
	if err := v1.Validate(); err != nil {
		t.Fatalf("版本元数据不完整: %v", err)
	}
	if _, err := contract.ComputeVersion("route_map", "fp", payload, 1.5, now); err == nil {
		t.Fatal("非法置信度应被拒绝")
	}
}

func TestTimeRoundTripThroughJSONV2(t *testing.T) {
	in := struct {
		At time.Time `json:"at"`
	}{At: time.Date(2026, 11, 8, 12, 34, 56, 0, time.UTC)}
	raw, err := contract.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		At time.Time `json:"at"`
	}
	if err := contract.Unmarshal(raw, &out); err != nil {
		t.Fatalf("time.Time 无法回读: %v (%s)", err, raw)
	}
	if !out.At.Equal(in.At) {
		t.Fatalf("时间不一致: %v != %v", out.At, in.At)
	}
}

func TestLenientUnmarshal(t *testing.T) {
	var out struct {
		Action string `json:"action"`
		Value  int    `json:"value"`
	}
	raw := "```json\n{\"action\":\"buy\",\"value\":3}\n```\n多余说明"
	if err := contract.LenientUnmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("容错解析失败: %v", err)
	}
	if out.Action != "buy" || out.Value != 3 {
		t.Fatalf("解析结果错误: %+v", out)
	}
	if err := contract.LenientUnmarshal([]byte("完全不是 JSON"), &out); err == nil {
		t.Fatal("非 JSON 输入必须报错")
	}
}

func TestUIBlockWhitelist(t *testing.T) {
	good := `{"id":"b1","type":"a2ui","title":"面板","props":{"label":"ok"},"components":[{"id":"c1","type":"button","props":{"label":"提交","action":"submit"}}]}`
	b, err := contract.ParseUIBlock([]byte(good))
	if err != nil {
		t.Fatalf("合法 UI Block 被拒绝: %v", err)
	}
	if b.Components[0].Type != "button" {
		t.Fatal("组件类型丢失")
	}
	badCases := []string{
		`{"id":"b","type":"unknown_block"}`,
		`{"id":"b","type":"text_block","props":{"script":"alert(1)"}}`,
		`{"id":"b","type":"text_block","props":{"html":"<script>x</script>"}}`,
		`{"id":"b","type":"a2ui","components":[{"id":"c","type":"iframe"}]}`,
		`{"id":"b","type":"a2ui","components":[{"id":"c","type":"button","props":{"onclick":"x"}}]}`,
		`{"id":"b","type":"text_block","data":{"text":"javascript:alert(1)"}}`,
		`{"id":"b","type":"a2ui","components":[{"id":"c","type":"text","props":{"text":"{{ secret }}"}}]}`,
	}
	for _, raw := range badCases {
		if _, err := contract.ParseUIBlock([]byte(raw)); err == nil {
			t.Errorf("非法 UI Block 未被拒绝: %s", raw)
		}
	}
	if len(contract.BlockTypes()) != 9 {
		t.Fatalf("BlockType 白名单应为 9 类，实际 %d", len(contract.BlockTypes()))
	}
	if len(contract.EventTypes()) != 14 {
		t.Fatalf("SSE 事件类型应为 14 类，实际 %d", len(contract.EventTypes()))
	}
}

func TestExecutionMatrixIsUniqueAndFailClosed(t *testing.T) {
	if got := contract.ActionFor(contract.SafetyCritical, true); got != contract.ActionConfirm {
		t.Fatalf("CRITICAL 必须 CONFIRM（对齐 Python 双源头），实际 %s", got)
	}
	if got := contract.ActionFor(contract.SafetySoftWrite, false); got != contract.ActionConfirm {
		t.Fatalf("SOFT_WRITE 必须 CONFIRM，实际 %s", got)
	}
	if got := contract.ActionFor(contract.SafetyHardWrite, false); got != contract.ActionConfirm {
		t.Fatalf("HARD_WRITE 必须 CONFIRM，实际 %s", got)
	}
	if got := contract.ActionFor("unknown", true); got != contract.ActionConfirm {
		t.Fatalf("未知等级必须 fail-closed，实际 %s", got)
	}
	if contract.RankPermission(contract.PermissionOperator) <= contract.RankPermission(contract.PermissionAuthenticated) {
		t.Fatal("权限序数不正确")
	}
}

func TestFailureKindsAndContextClassification(t *testing.T) {
	kinds := []contract.FailureKind{
		contract.FailureParameter, contract.FailurePolicyRejected,
		contract.FailureApprovalRejected, contract.FailureTransport,
		contract.FailureUpstream, contract.FailureTimeout,
		contract.FailureCancelled, contract.FailurePersistence,
	}
	if len(kinds) != 8 {
		t.Fatalf("失败类型应为 8 类，实际 %d", len(kinds))
	}
	for _, k := range kinds {
		if !contract.IsValidKind(k) {
			t.Errorf("失败类型 %s 未纳入白名单", k)
		}
	}
	if contract.ClassifyUpstreamStatus(204) != nil {
		t.Fatal("2xx 不应归类为失败")
	}
	if f := contract.ClassifyUpstreamStatus(503); f.Kind != contract.FailureUpstream || !f.Retryable {
		t.Fatalf("上游 503 分类错误: %+v", f)
	}
}

func TestGraphArtifactValidateRejectsCrossVersionBinding(t *testing.T) {
	now := time.Now().UTC()
	v, err := contract.ComputeVersion("route_map", "fp", []string{"GET:/x"}, 0.9, now)
	if err != nil {
		t.Fatal(err)
	}
	cv, err := contract.ComputeVersion("capability_graph", "fp", []string{"cap"}, 0.9, now)
	if err != nil {
		t.Fatal(err)
	}
	artifact := contract.GraphArtifact{
		ProjectID: "p1",
		RouteMap: contract.RouteMap{
			Version: v, ProjectID: "p1", SourceFingerprint: "fp", DiscoveredAt: now,
			Routes: []contract.RouteInfo{{RouteID: "GET:/x", Method: "GET", Path: "/x"}},
		},
		CapabilityGraph: contract.CapabilityGraph{
			Version: cv, ProjectID: "p1", RouteMapVersionID: v.ID, GeneratedAt: now,
			Capabilities: []contract.Capability{{
				CapabilityID: "cap1", RouteID: "GET:/x", Safety: contract.SafetyReadonlySafe,
			}},
		},
	}
	if err := artifact.Validate(); err != nil {
		t.Fatalf("合法契约被拒绝: %v", err)
	}
	broken := artifact
	broken.CapabilityGraph.RouteMapVersionID = "other-version"
	if err := broken.Validate(); err == nil {
		t.Fatal("跨版本绑定必须被拒绝")
	}
	broken = artifact
	broken.CapabilityGraph.Capabilities[0].RouteID = "GET:/unknown"
	if err := broken.Validate(); err == nil {
		t.Fatal("能力引用不存在的 route_id 必须被拒绝")
	}
}

func TestNewRouteIDAndDeterministicID(t *testing.T) {
	if got := contract.NewRouteID("get", "users/"); got != "GET:/users" {
		t.Fatalf("route_id 规范化错误: %s", got)
	}
	stableA := contract.DeterministicID("a", "b")
	stableB := contract.DeterministicID("a", "b")
	other := contract.DeterministicID("a", "c")
	if stableA != stableB {
		t.Fatal("确定性 ID 不稳定")
	}
	if stableA == other {
		t.Fatal("不同输入必须产生不同 ID")
	}
	idA, idB := contract.NewID(), contract.NewID()
	if idA == idB {
		t.Fatal("UUID 重复")
	}
	if !strings.Contains(contract.NewID(), "-") {
		t.Fatal("UUID 格式异常")
	}
}

package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/store"
	"lui-for-all/backend/internal/store/memory"
	"lui-for-all/backend/internal/store/wal"
)

func now() time.Time { return time.Date(2026, 11, 8, 1, 2, 3, 0, time.UTC) }

func makeArtifact(t *testing.T, projectID, fingerprint, seed string) contract.GraphArtifact {
	t.Helper()
	ts := now()
	rv, err := contract.ComputeVersion("route_map", fingerprint, seed+"-routes", 0.9, ts)
	if err != nil {
		t.Fatal(err)
	}
	cv, err := contract.ComputeVersion("capability_graph", fingerprint, seed+"-caps", 0.9, ts)
	if err != nil {
		t.Fatal(err)
	}
	a := contract.GraphArtifact{
		ProjectID: projectID,
		RouteMap: contract.RouteMap{
			Version: rv, ProjectID: projectID, SourceFingerprint: fingerprint,
			Routes: []contract.RouteInfo{{
				RouteID: "GET:/things", Method: "GET", Path: "/things",
				Parameters: []contract.Parameter{{Name: "id", In: "query", Type: "string"}},
				Responses:  []contract.ResponseSpec{{StatusCode: 200, Description: "ok"}},
			}},
			DiscoveredAt: ts, BuildStatus: contract.BuildBuilding, Confidence: 0.9,
			PolicyMetadata: map[string]any{"matrix": "v1"},
		},
		CapabilityGraph: contract.CapabilityGraph{
			Version: cv, ProjectID: projectID, RouteMapVersionID: rv.ID, GeneratedAt: ts,
			Capabilities: []contract.Capability{{
				CapabilityID: "cap1", RouteID: "GET:/things",
				Safety: contract.SafetyReadonlySafe, Confidence: 0.9,
				EvidenceRefs: []contract.EvidenceRef{{Type: "openapi", Source: "x", Confidence: 0.9}},
			}},
			BuildStatus: contract.BuildBuilding, Confidence: 0.9,
			PolicyMetadata: map[string]any{"matrix": "v1"},
		},
	}
	if err := a.Validate(); err != nil {
		t.Fatalf("测试夹具不合法: %v", err)
	}
	return a
}

func TestMemoryEventSeqAndDedup(t *testing.T) {
	ctx := context.Background()
	f := store.New(memory.New())
	base := contract.TaskEvent{TaskRunID: "run-1", Type: contract.EventTaskStarted, DedupKey: "d1", Payload: map[string]any{"a": 1}}
	e1, err := f.AppendEvent(ctx, base)
	if err != nil || e1.Seq != 1 {
		t.Fatalf("首条事件序号错误: %+v %v", e1, err)
	}
	base.DedupKey = "d2"
	e2, err := f.AppendEvent(ctx, base)
	if err != nil || e2.Seq != 2 {
		t.Fatalf("第二条事件序号错误: %+v %v", e2, err)
	}
	base.DedupKey = "d1"
	again, err := f.AppendEvent(ctx, base)
	if err != nil || again.Seq != 1 {
		t.Fatalf("重复事件应返回原序号: %+v %v", again, err)
	}
	events, err := f.ListEvents(ctx, "run-1", 0)
	if err != nil || len(events) != 2 {
		t.Fatalf("事件去重失败: %d %v", len(events), err)
	}
	after, err := f.ListEvents(ctx, "run-1", 1)
	if err != nil || len(after) != 1 || after[0].Seq != 2 {
		t.Fatalf("按序号读取失败: %+v %v", after, err)
	}
}

func TestIdempotencyClaimAndComplete(t *testing.T) {
	ctx := context.Background()
	f := store.New(memory.New())
	rec, acquired, err := f.Claim(ctx, "key-1", "run-1", "step-1", now())
	if err != nil || !acquired {
		t.Fatalf("首次占用失败: %+v %v", rec, err)
	}
	_, acquired, err = f.Claim(ctx, "key-1", "run-1", "step-1", now().Add(time.Second))
	if err != nil || acquired {
		t.Fatal("重复占用必须返回 acquired=false")
	}
	if err := f.Complete(ctx, "key-1", map[string]any{"password": "abc"}, contract.FailureNone, now()); err != nil {
		t.Fatal(err)
	}
	stored, err := f.GetIdempotency(ctx, "key-1")
	if err != nil || stored.Status != store.IdempotencyCompleted {
		t.Fatalf("幂等记录未完成: %+v %v", stored, err)
	}
	if stored.Result["password"] != "***REDACTED***" {
		t.Fatalf("幂等结果未脱敏: %+v", stored.Result)
	}
}

func TestGraphCommitIsTransactionalAndInvalidatesOld(t *testing.T) {
	ctx := context.Background()
	f := store.New(memory.New())
	first := makeArtifact(t, "p1", "fp", "v1")
	if err := f.CommitGraph(ctx, first, now()); err != nil {
		t.Fatal(err)
	}
	active, err := f.ActiveGraph(ctx, "p1")
	if err != nil || active.RouteMap.Version.ID != first.RouteMap.Version.ID {
		t.Fatalf("发布失败: %+v %v", active, err)
	}
	// 完整回读：参数、响应与策略元数据不得丢失。
	if len(active.RouteMap.Routes[0].Parameters) != 1 || len(active.RouteMap.Routes[0].Responses) != 1 {
		t.Fatal("回读丢失参数或响应规格")
	}
	if active.RouteMap.PolicyMetadata["matrix"] != "v1" || len(active.CapabilityGraph.Capabilities[0].EvidenceRefs) != 1 {
		t.Fatal("回读丢失策略元数据或证据")
	}
	second := makeArtifact(t, "p1", "fp", "v2")
	if err := f.CommitGraph(ctx, second, now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	versions, err := f.GraphVersions(ctx, "p1")
	if err != nil || len(versions) != 2 {
		t.Fatalf("历史版本数量错误: %d %v", len(versions), err)
	}
	old, err := f.GraphVersion(ctx, "p1", first.RouteMap.Version.ID)
	if err != nil {
		t.Fatal(err)
	}
	if old.Active || old.RouteMap.BuildStatus != contract.BuildInvalidated {
		t.Fatalf("旧版本未失效: %+v", old.RouteMap.BuildStatus)
	}
	newActive, _ := f.ActiveGraph(ctx, "p1")
	if newActive.RouteMap.Version.ID != second.RouteMap.Version.ID || !newActive.Active {
		t.Fatal("active 未切换到新版本")
	}
}

func TestWALReplayRestoresAllState(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.wal")
	engine, err := wal.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	f := store.New(engine)
	if err := f.PutProject(ctx, store.Project{ID: "p1", Name: "项目一", Slug: "p1"}); err != nil {
		t.Fatal(err)
	}
	if err := f.PutSession(ctx, store.Session{ID: "s1", ProjectID: "p1"}); err != nil {
		t.Fatal(err)
	}
	if err := f.CreateTaskRun(ctx, contract.TaskRun{ID: "r1", ProjectID: "p1", Status: contract.TaskResultUnknown}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.AppendEvent(ctx, contract.TaskEvent{TaskRunID: "r1", Type: contract.EventTaskStarted, DedupKey: "e1"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Claim(ctx, "idem-1", "r1", "st1", now()); err != nil {
		t.Fatal(err)
	}
	if err := f.CommitGraph(ctx, makeArtifact(t, "p1", "fp", "v1"), now()); err != nil {
		t.Fatal(err)
	}
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := wal.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	g := store.New(reopened)
	p, err := g.GetProject(ctx, "p1")
	if err != nil || p.Name != "项目一" {
		t.Fatalf("项目未恢复: %+v %v", p, err)
	}
	run, err := g.GetTaskRun(ctx, "r1")
	if err != nil || run.Status != contract.TaskResultUnknown {
		t.Fatalf("任务四态未恢复: %+v %v", run, err)
	}
	events, err := g.ListEvents(ctx, "r1", 0)
	if err != nil || len(events) != 1 || events[0].Seq != 1 {
		t.Fatalf("事件序号未恢复: %+v %v", events, err)
	}
	if reopened.NextSeq(ctx) != 1 {
		t.Fatal("WAL 序号计数器未恢复")
	}
	if _, err := g.GetIdempotency(ctx, "idem-1"); err != nil {
		t.Fatalf("幂等记录未恢复: %v", err)
	}
	graph, err := g.ActiveGraph(ctx, "p1")
	if err != nil || !graph.Active {
		t.Fatalf("图产物未恢复: %+v %v", graph, err)
	}
	sessions, _ := g.ListSessions(ctx, "p1")
	if len(sessions) != 1 {
		t.Fatal("会话未恢复")
	}
}

func TestWALRejectsCorruptedLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.wal")
	if err := os.WriteFile(path, []byte("{not-json}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := wal.Open(path); err == nil {
		t.Fatal("损坏的 WAL 必须拒绝启动")
	}
}

func TestNotFoundErrors(t *testing.T) {
	ctx := context.Background()
	f := store.New(memory.New())
	if _, err := f.GetTaskRun(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("应返回 ErrNotFound，实际 %v", err)
	}
	if _, err := f.ActiveGraph(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("应返回 ErrNotFound，实际 %v", err)
	}
}

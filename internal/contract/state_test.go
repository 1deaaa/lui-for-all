package contract_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"lui-for-all/backend/internal/contract"
)

func TestApprovalStateMachineCoversAllBehaviours(t *testing.T) {
	now := time.Date(2026, 11, 8, 8, 0, 0, 0, time.UTC)
	makeApproval := func() contract.Approval {
		return contract.Approval{
			ID: "a1", WriteID: "w1", BatchID: "b1", TaskRunID: "r1",
			Status: contract.ApprovalPending, ExpiresAt: now.Add(5 * time.Minute),
			CreatedAt: now, UpdatedAt: now,
		}
	}
	approve := contract.ApprovalDecision{
		ApprovalID: "a1", WriteID: "w1", ApprovedIDs: []string{"w1"}, Principal: "admin",
	}
	a := makeApproval()
	status, err := a.Apply(approve, now)
	if err != nil || status != contract.ApprovalApproved || a.DecidedBy != "admin" {
		t.Fatalf("批准失败: %s %+v %v", status, a, err)
	}
	status, err = a.Apply(approve, now)
	if err != nil || status != contract.ApprovalDuplicate {
		t.Fatalf("重复提交应为 duplicate: %s %v", status, err)
	}
	if err := a.Resume(now); err != nil || a.Status != contract.ApprovalResumed {
		t.Fatalf("恢复失败: %v %s", err, a.Status)
	}
	if err := a.Resume(now); err != nil {
		t.Fatalf("重复恢复应幂等: %v", err)
	}

	b := makeApproval()
	reject := contract.ApprovalDecision{ApprovalID: "a1", WriteID: "w1"}
	status, err = b.Apply(reject, now)
	if err != nil || status != contract.ApprovalRejected {
		t.Fatalf("拒绝失败: %s %v", status, err)
	}
	if _, err := b.Apply(approve, now); err == nil {
		t.Fatal("已有相反决定后不得重复提交批准")
	}
	if err := b.Revoke(now); err == nil {
		t.Fatal("未批准的审批不得撤销")
	}

	c := makeApproval()
	if err := c.Revoke(now); err == nil {
		t.Fatal("pending 状态不得撤销")
	}
	status, err = c.Apply(approve, now.Add(10*time.Minute))
	if err == nil || status != contract.ApprovalExpired || c.Status != contract.ApprovalExpired {
		t.Fatalf("过期审批必须被拒绝并落为 expired: %s %+v %v", status, c, err)
	}
	d := makeApproval()
	if _, err := d.Apply(approve, now); err != nil {
		t.Fatal(err)
	}
	if err := d.Revoke(now); err != nil || d.Status != contract.ApprovalRevoked {
		t.Fatalf("撤销失败: %v %s", err, d.Status)
	}
	e := makeApproval()
	if _, err := e.Apply(contract.ApprovalDecision{ApprovalID: "other"}, now); err == nil {
		t.Fatal("审批单编号不匹配必须被拒绝")
	}
}

func TestTaskRunFourStateRecovery(t *testing.T) {
	cases := []struct {
		status contract.TaskStatus
		want   contract.RecoveryState
	}{
		{contract.TaskPending, contract.RecoveryNotExecuted},
		{contract.TaskWaitingParams, contract.RecoveryNotExecuted},
		{contract.TaskRunning, contract.RecoveryInProgress},
		{contract.TaskWaitingApproval, contract.RecoveryInProgress},
		{contract.TaskCompleted, contract.RecoveryCompleted},
		{contract.TaskFailed, contract.RecoveryCompleted},
		{contract.TaskCancelled, contract.RecoveryCompleted},
		{contract.TaskResultUnknown, contract.RecoveryUnknown},
	}
	for _, tc := range cases {
		run := contract.TaskRun{Status: tc.status}
		if got := run.Recover(); got != tc.want {
			t.Errorf("状态 %s 应判定 %s，实际 %s", tc.status, tc.want, got)
		}
	}
	for _, status := range []contract.TaskStatus{contract.TaskCompleted, contract.TaskFailed, contract.TaskCancelled} {
		if !(contract.TaskRun{Status: status}).IsTerminal() {
			t.Errorf("%s 应为终态", status)
		}
	}
	waiting := contract.TaskRun{Status: contract.TaskWaitingApproval, CheckpointID: "ck1"}
	if !waiting.CanResume() {
		t.Fatal("带 checkpoint 的待审批任务应可恢复")
	}
	if (contract.TaskRun{Status: contract.TaskWaitingApproval}).CanResume() {
		t.Fatal("缺少 checkpoint 的任务不得恢复")
	}
}

func TestDiffRouteIDsAndPrincipalScope(t *testing.T) {
	old := &contract.RouteMap{Routes: []contract.RouteInfo{
		{RouteID: "GET:/a"}, {RouteID: "POST:/b"}, {RouteID: "DELETE:/c"},
	}}
	next := &contract.RouteMap{Routes: []contract.RouteInfo{
		{RouteID: "GET:/a"}, {RouteID: "PUT:/b"}, {RouteID: "GET:/d"},
	}}
	added, removed := contract.DiffRouteIDs(old, next)
	if len(added) != 2 || len(removed) != 2 {
		t.Fatalf("差异计算错误: added=%v removed=%v", added, removed)
	}
	if added[0] != "GET:/d" || removed[0] != "DELETE:/c" {
		t.Fatalf("差异未按 route_id 排序: %v %v", added, removed)
	}
	admin := contract.Principal{Subject: "admin", Kind: "admin"}
	user := contract.Principal{Subject: "user", Kind: "user", ProjectID: "p1", Scopes: []string{"read"}}
	if !admin.HasProjectScope("any") || !user.HasProjectScope("p1") || user.HasProjectScope("p2") {
		t.Fatal("项目边界判定错误")
	}
	if !user.HasScope("read") || user.HasScope("write") {
		t.Fatal("作用域判定错误")
	}
	if (contract.Principal{Kind: "user", Scopes: []string{"*"}}).HasScope("write") != true {
		t.Fatal("通配作用域应生效")
	}
}

func TestUIBlockNestedValidation(t *testing.T) {
	raw := `{"id":"b","type":"a2ui","components":[
      {"id":"c1","type":"heading","props":{"text":"标题"},"children":[
        {"id":"c2","type":"text","props":{"text":"正常"}}
      ]}
    ]}`
	if _, err := contract.ParseUIBlock([]byte(raw)); err != nil {
		t.Fatalf("嵌套组件树被误拒: %v", err)
	}
	duplicates := `{"id":"b","type":"a2ui","components":[
      {"id":"dup","type":"text"},{"id":"dup","type":"text"}]}`
	if _, err := contract.ParseUIBlock([]byte(duplicates)); err == nil {
		t.Fatal("组件 id 重复必须被拒绝")
	}
	childScript := `{"id":"b","type":"a2ui","components":[
      {"id":"c","type":"heading","props":{"text":"ok"},"children":[
        {"id":"d","type":"text","props":{"text":"<script>x</script>"}}]}]}`
	if _, err := contract.ParseUIBlock([]byte(childScript)); err == nil {
		t.Fatal("嵌套组件中的脚本必须被拒绝")
	}
}

func TestContextFailureClassification(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if f := contract.ClassifyContextError(ctx, ctx.Err()); f.Kind != contract.FailureCancelled {
		t.Fatalf("取消应归类 cancelled，实际 %s", f.Kind)
	}
	expired, cancel2 := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel2()
	<-expired.Done()
	if f := contract.ClassifyContextError(expired, expired.Err()); f.Kind != contract.FailureTimeout {
		t.Fatalf("超时应归类 timeout，实际 %s", f.Kind)
	}
	wrapped := contract.NewFailure(contract.FailurePersistence, "落库失败", errors.New("disk full"))
	if !errors.Is(wrapped, wrapped.Cause) {
		t.Fatal("Failure 应支持 errors.Is 解包")
	}
	if wrapped.Error() == "" || contract.IsValidKind(contract.FailureNone) {
		t.Fatal("Failure 错误文本或类型白名单异常")
	}
}

// 迁移工具测试：逐文件硬校验、--allow-missing 显式跳过、Python 全量表覆盖、
// WAL Setting 命名空间落账与迁移报告完整性。
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lui-for-all/backend/internal/store"
	"lui-for-all/backend/internal/store/wal"
)

// writeEntityFiles 按完整实体清单生成导出文件；override 覆盖内容，
// skip 指定不生成的文件，用于构造缺失场景。
func writeEntityFiles(t *testing.T, dir string, override map[string]string, skip map[string]bool) {
	t.Helper()
	for _, spec := range entitySpecs {
		if skip[spec.Name] {
			continue
		}
		content := "[]"
		if v, ok := override[spec.Name]; ok {
			content = v
		}
		path := filepath.Join(dir, spec.Name+".json")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("写入 %s 失败: %v", path, err)
		}
	}
}

func findReport(r migrationReport, name string) (entityReport, bool) {
	for _, e := range r.Entities {
		if e.Name == name {
			return e, true
		}
	}
	return entityReport{}, false
}

func reportText(t *testing.T, r migrationReport) string {
	t.Helper()
	var buf strings.Builder
	if err := r.Print(&buf); err != nil {
		t.Fatalf("输出迁移报告失败: %v", err)
	}
	return buf.String()
}

func openFacade(t *testing.T, walPath string) (*store.Facade, func()) {
	t.Helper()
	engine, err := wal.Open(walPath)
	if err != nil {
		t.Fatal(err)
	}
	return store.New(engine), func() {
		if err := engine.Close(); err != nil {
			t.Errorf("关闭 WAL 失败: %v", err)
		}
	}
}

func TestRunImportsLegacyExport(t *testing.T) {
	dir := t.TempDir()
	override := map[string]string{
		"projects":    `[{"id":"p1","name":"旧项目","slug":"p1"}]`,
		"sessions":    `[{"id":"s1","project_id":"p1","title":"旧会话"}]`,
		"messages":    `[{"id":"m1","session_id":"s1","role":"user","content":"你好"}]`,
		"task_runs":   `[{"id":"run-1","project_id":"p1","session_id":"s1","status":"completed"}]`,
		"task_events": `[{"task_run_id":"run-1","type":"task_started","payload":{"a":1}}]`,
		"settings":    `[{"key":"global","value":{"k":"v"}}]`,
	}
	// 旧导出只含 6 类实体文件，其余文件不生成，由 --allow-missing 显式跳过。
	skip := map[string]bool{}
	for _, spec := range entitySpecs {
		if _, ok := override[spec.Name]; !ok {
			skip[spec.Name] = true
		}
	}
	writeEntityFiles(t, dir, override, skip)

	walPath := filepath.Join(t.TempDir(), "migrated.wal")
	report, err := runWithOptions(dir, walPath, true)
	if err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	if report.HasFailures() {
		t.Fatalf("允许缺失时不应有失败实体: %s", reportText(t, report))
	}
	skipped := 0
	for _, e := range report.Entities {
		skipped += e.Skipped
	}
	if skipped != len(entitySpecs)-len(override) {
		t.Fatalf("跳过实体数不符，期望 %d 实际 %d", len(entitySpecs)-len(override), skipped)
	}

	f, closeFn := openFacade(t, walPath)
	defer closeFn()
	ctx := context.Background()
	p, err := f.GetProject(ctx, "p1")
	if err != nil || p.Name != "旧项目" {
		t.Fatalf("项目未回灌: %+v %v", p, err)
	}
	sessions, err := f.ListSessions(ctx, "p1")
	if err != nil || len(sessions) != 1 {
		t.Fatalf("会话未回灌: %d %v", len(sessions), err)
	}
	run, err := f.GetTaskRun(ctx, "run-1")
	if err != nil || run.Status != "completed" {
		t.Fatalf("任务未回灌: %+v %v", run, err)
	}
	events, err := f.ListEvents(ctx, "run-1", 0)
	if err != nil || len(events) != 1 || events[0].Seq != 1 {
		t.Fatalf("事件未回灌或序号错误: %+v %v", events, err)
	}
	if _, err := f.GetSetting(ctx, "global"); err != nil {
		t.Fatalf("设置未回灌: %v", err)
	}
}

func TestRunRejectsEmptyExport(t *testing.T) {
	if err := run(t.TempDir(), filepath.Join(t.TempDir(), "x.wal")); err == nil {
		t.Fatal("空导出目录必须报错")
	}
}

func TestFullEntityCoverageAndSettingNamespace(t *testing.T) {
	dir := t.TempDir()
	override := map[string]string{
		"projects":               `[{"id":"p1","name":"项目","slug":"p1"}]`,
		"settings":               `[{"key":"global","value":{"safety_default_action":"confirm"}}]`,
		"platforms":              `[{"id":1,"name":"平台","base_url":"https://api.example.com"}]`,
		"models":                 `[{"id":1,"platform_id":1,"model_name":"gpt-x"}]`,
		"credit_accounts":        `[{"id":1,"user_id":"u1","billing_scope":"sys_paid","credit_balance":12.5,"status":"active"}]`,
		"redeem_codes":           `[{"id":1,"code":"ABC","credit_amount":10,"code_type":"single","status":"active"}]`,
		"credit_ledger":          `[{"id":1,"user_id":"u1","delta_credit":10,"balance_after":12.5,"reason_type":"redeem"}]`,
		"redeem_code_usages":     `[{"id":1,"redeem_code_id":1,"user_id":"u1","delta_credit":10,"balance_after":12.5}]`,
		"credit_grant_campaigns": `[{"id":1,"credit_amount":100,"grant_scope":"current_users","status":"active"}]`,
		"users":                  `[{"id":1,"username":"admin","role":"admin"}]`,
	}
	writeEntityFiles(t, dir, override, nil)

	walPath := filepath.Join(t.TempDir(), "full.wal")
	report, err := runWithOptions(dir, walPath, false)
	if err != nil {
		t.Fatalf("全实体严格迁移失败: %v\n%s", err, reportText(t, report))
	}
	if len(report.Entities) != len(entitySpecs) {
		t.Fatalf("报告实体数应为 %d，实际 %d", len(entitySpecs), len(report.Entities))
	}
	required := requiredEntityNames()
	for _, name := range required {
		e, ok := findReport(report, name)
		if !ok {
			t.Fatalf("报告缺少必需实体 %q", name)
		}
		if e.Failed != 0 || e.Err != "" {
			t.Fatalf("必需实体 %q 迁移异常: %+v", name, e)
		}
	}

	f, closeFn := openFacade(t, walPath)
	defer closeFn()
	ctx := context.Background()
	// 新增实体完整写入 WAL 的 Setting 命名空间，原始字段零丢失。
	setting, err := f.GetSetting(ctx, "migrate:credit_accounts")
	if err != nil {
		t.Fatalf("credit_accounts 未写入 Setting 命名空间: %v", err)
	}
	value, ok := setting.Value.(map[string]any)
	if !ok {
		t.Fatalf("Setting 值结构异常: %T", setting.Value)
	}
	if value["entity"] != "credit_accounts" || fmt.Sprint(value["count"]) != "1" {
		t.Fatalf("Setting 元数据异常: %+v", value)
	}
	rows, ok := value["rows"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("Setting 未保存原始行: %+v", value["rows"])
	}
	row, _ := rows[0].(map[string]any)
	if fmt.Sprint(row["credit_balance"]) != "12.5" || row["billing_scope"] != "sys_paid" {
		t.Fatalf("原始行字段丢失: %+v", row)
	}
	for _, name := range []string{"platforms", "models", "quota_policies", "users", "credit_ledger", "redeem_codes", "redeem_code_usages", "credit_grant_campaigns"} {
		if _, err := f.GetSetting(ctx, "migrate:"+name); err != nil {
			t.Fatalf("实体 %q 未写入 Setting 命名空间: %v", name, err)
		}
	}
}

func TestStrictModeRejectsMissingFile(t *testing.T) {
	dir := t.TempDir()
	writeEntityFiles(t, dir, nil, map[string]bool{"credit_accounts": true})
	walPath := filepath.Join(t.TempDir(), "missing.wal")

	report, err := runWithOptions(dir, walPath, false)
	if err == nil {
		t.Fatal("严格模式下缺失文件必须报错")
	}
	if !report.HasFailures() {
		t.Fatal("报告必须计入失败实体")
	}
	e, ok := findReport(report, "credit_accounts")
	if !ok || e.Failed != 1 || !strings.Contains(e.Err, "读取文件") {
		t.Fatalf("缺失文件未被明确报错并计入汇总: %+v", e)
	}
}

func TestStrictModeRejectsCorruptJSON(t *testing.T) {
	dir := t.TempDir()
	writeEntityFiles(t, dir, map[string]string{"models": `{broken json`}, nil)
	walPath := filepath.Join(t.TempDir(), "corrupt.wal")

	report, err := runWithOptions(dir, walPath, false)
	if err == nil {
		t.Fatal("严格模式下 JSON 损坏必须报错")
	}
	e, ok := findReport(report, "models")
	if !ok || e.Failed != 1 || !strings.Contains(e.Err, "JSON 损坏") {
		t.Fatalf("损坏文件未被明确报错并计入汇总: %+v", e)
	}
}

func TestAllowMissingSkipsMissingAndCorruptExplicitly(t *testing.T) {
	dir := t.TempDir()
	writeEntityFiles(t, dir, map[string]string{
		"models":   `{broken json`,
		"projects": `[{"id":"p1","name":"项目","slug":"p1"}]`,
	}, map[string]bool{"users": true})
	walPath := filepath.Join(t.TempDir(), "allow.wal")

	report, err := runWithOptions(dir, walPath, true)
	if err != nil {
		t.Fatalf("显式允许跳过后不应返回错误: %v", err)
	}
	if report.HasFailures() {
		t.Fatalf("显式允许跳过后不应有失败实体: %s", reportText(t, report))
	}
	for _, name := range []string{"users", "models"} {
		e, ok := findReport(report, name)
		if !ok || e.Skipped != 1 || e.Err == "" {
			t.Fatalf("被跳过的实体 %q 必须明确记录原因: %+v", name, e)
		}
	}
	projects, ok := findReport(report, "projects")
	if !ok || projects.Success != 1 {
		t.Fatalf("未跳过的实体应正常写入: %+v", projects)
	}
	f, closeFn := openFacade(t, walPath)
	defer closeFn()
	if _, err := f.GetProject(context.Background(), "p1"); err != nil {
		t.Fatalf("允许跳过后其余实体未写入: %v", err)
	}
}

func TestMigrationReportContainsCountsAndDuration(t *testing.T) {
	dir := t.TempDir()
	writeEntityFiles(t, dir, nil, nil)
	walPath := filepath.Join(t.TempDir(), "report.wal")

	report, err := runWithOptions(dir, walPath, false)
	if err != nil {
		t.Fatalf("全量空表迁移失败: %v", err)
	}
	if report.Duration < 0 {
		t.Fatal("报告总耗时不能为负")
	}
	text := reportText(t, report)
	for _, want := range []string{"总耗时", "成功", "失败", "跳过", "合计", "credit_grant_campaigns", "settings"} {
		if !strings.Contains(text, want) {
			t.Fatalf("迁移报告缺少 %q:\n%s", want, text)
		}
	}
	for _, spec := range entitySpecs {
		if !strings.Contains(text, spec.Name) {
			t.Fatalf("迁移报告缺少实体 %q", spec.Name)
		}
	}
}

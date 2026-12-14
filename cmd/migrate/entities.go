// 迁移实体清单与写入实现。
//
// 覆盖面按 Python 原版 backend/app/llm/agent_matchbox/models.py 的全部表补齐，
// 并纳入项目、图契约、会话、消息、任务、事件、审批与设置。
// Go 版 WAL 的强类型实体走各自的 Facade 写入口；Python 全量表中在
// store/matchbox 层尚无对应强类型存储的实体，统一以 Setting 命名空间写入：
// 原始 JSON 行完整保存在 store.Setting.Value 中，字段零丢失。
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/store"
)

// entityReport 是单类实体的迁移结果。Success / Failed 按记录条数统计，
// Skipped 按被显式跳过的实体文件数统计；Err 保留明确的失败原因。
type entityReport struct {
	Name    string
	Success int
	Failed  int
	Skipped int
	Err     string
}

// migrationReport 汇总每类实体的结果与总耗时。
type migrationReport struct {
	Entities []entityReport
	Duration time.Duration
}

// HasFailures 报告是否存在失败实体，供 main 决定非零退出。
func (r migrationReport) HasFailures() bool {
	for _, e := range r.Entities {
		if e.Failed > 0 {
			return true
		}
	}
	return false
}

// Print 输出完整迁移报告：每类实体成功/失败/跳过数、错误原因与总耗时。
func (r migrationReport) Print(w io.Writer) error {
	if _, err := fmt.Fprintf(w, "迁移报告 %s 总耗时 %s\n", time.Now().UTC().Format(time.RFC3339), r.Duration); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(w, "实体                        成功   失败   跳过   说明"); err != nil {
		return err
	}
	totalSuccess, totalFailed, totalSkipped := 0, 0, 0
	for _, e := range r.Entities {
		if _, err := fmt.Fprintf(w, "  %-24s %6d %6d %6d   %s\n",
			e.Name, e.Success, e.Failed, e.Skipped, e.Err); err != nil {
			return err
		}
		totalSuccess += e.Success
		totalFailed += e.Failed
		totalSkipped += e.Skipped
	}
	if _, err := fmt.Fprintf(w, "合计                        %6d %6d %6d\n",
		totalSuccess, totalFailed, totalSkipped); err != nil {
		return err
	}
	return nil
}

// applyFunc 把一份已校验的 JSON 文件写入 WAL，返回成功写入的记录条数。
type applyFunc func(ctx context.Context, f *store.Facade, now time.Time, raw []byte) (int, error)

// entitySpec 描述一个待迁移的 JSON 文件。
type entitySpec struct {
	Name  string
	Apply applyFunc
}

// loadEntityFile 逐文件硬校验：文件不存在、读取失败、JSON 损坏都明确报错，
// 绝不以空数据静默跳过。校验通过的条件是内容为合法的 JSON 数组。
func loadEntityFile(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取文件 %q 失败: %w", path, err)
	}
	var rows []map[string]any
	if err := contract.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("文件 %q 的 JSON 损坏: %w", path, err)
	}
	return raw, nil
}

// entityPath 返回实体文件名对应的完整路径。
func entityPath(from, name string) string {
	return filepath.Join(from, name+".json")
}

// applySettingRows 把 Python 全量表中尚无 Go 强类型存储的实体，
// 以完整原始 JSON 行写入 WAL 的 Setting 命名空间，保证数据不丢。
func applySettingRows(name string) applyFunc {
	return func(ctx context.Context, f *store.Facade, now time.Time, raw []byte) (int, error) {
		var rows []map[string]any
		if err := contract.Unmarshal(raw, &rows); err != nil {
			return 0, fmt.Errorf("%s.json 反序列化失败: %w", name, err)
		}
		setting := store.Setting{
			Key: "migrate:" + name,
			Value: map[string]any{
				"entity": name,
				"count":  len(rows),
				"rows":   rows,
			},
			UpdatedAt: now,
		}
		if err := f.PutSetting(ctx, setting); err != nil {
			return 0, fmt.Errorf("%s 写入 Setting 命名空间失败: %w", name, err)
		}
		return len(rows), nil
	}
}

// ─────────────────────────────────────────
// 强类型实体写入（store.Facade 已有对应存储）
// ─────────────────────────────────────────

func applyProjects(ctx context.Context, f *store.Facade, _ time.Time, raw []byte) (int, error) {
	var rows []store.Project
	if err := contract.Unmarshal(raw, &rows); err != nil {
		return 0, fmt.Errorf("projects.json 反序列化失败: %w", err)
	}
	for i, row := range rows {
		if err := f.PutProject(ctx, row); err != nil {
			return i, fmt.Errorf("第 %d 条项目写入失败: %w", i+1, err)
		}
	}
	return len(rows), nil
}

func applyGraphs(ctx context.Context, f *store.Facade, now time.Time, raw []byte) (int, error) {
	var rows []contract.GraphArtifact
	if err := contract.Unmarshal(raw, &rows); err != nil {
		return 0, fmt.Errorf("graphs.json 反序列化失败: %w", err)
	}
	for i, row := range rows {
		if err := f.CommitGraph(ctx, row, now); err != nil {
			return i, fmt.Errorf("第 %d 份图契约写入失败: %w", i+1, err)
		}
	}
	return len(rows), nil
}

func applySessions(ctx context.Context, f *store.Facade, _ time.Time, raw []byte) (int, error) {
	var rows []store.Session
	if err := contract.Unmarshal(raw, &rows); err != nil {
		return 0, fmt.Errorf("sessions.json 反序列化失败: %w", err)
	}
	for i, row := range rows {
		if err := f.PutSession(ctx, row); err != nil {
			return i, fmt.Errorf("第 %d 条会话写入失败: %w", i+1, err)
		}
	}
	return len(rows), nil
}

func applyMessages(ctx context.Context, f *store.Facade, _ time.Time, raw []byte) (int, error) {
	var rows []store.Message
	if err := contract.Unmarshal(raw, &rows); err != nil {
		return 0, fmt.Errorf("messages.json 反序列化失败: %w", err)
	}
	for i, row := range rows {
		if err := f.PutMessage(ctx, row); err != nil {
			return i, fmt.Errorf("第 %d 条消息写入失败: %w", i+1, err)
		}
	}
	return len(rows), nil
}

func applyTaskRuns(ctx context.Context, f *store.Facade, _ time.Time, raw []byte) (int, error) {
	var rows []contract.TaskRun
	if err := contract.Unmarshal(raw, &rows); err != nil {
		return 0, fmt.Errorf("task_runs.json 反序列化失败: %w", err)
	}
	for i, row := range rows {
		if err := f.CreateTaskRun(ctx, row); err != nil {
			return i, fmt.Errorf("第 %d 条任务写入失败: %w", i+1, err)
		}
	}
	return len(rows), nil
}

func applyTaskEvents(ctx context.Context, f *store.Facade, _ time.Time, raw []byte) (int, error) {
	var rows []contract.TaskEvent
	if err := contract.Unmarshal(raw, &rows); err != nil {
		return 0, fmt.Errorf("task_events.json 反序列化失败: %w", err)
	}
	for i, row := range rows {
		if row.DedupKey == "" {
			row.DedupKey = contract.DeterministicID("migrated-event",
				row.TaskRunID, string(row.Type), fmt.Sprint(row.OccurredAt.UnixNano()))
		}
		if _, err := f.AppendEvent(ctx, row); err != nil {
			return i, fmt.Errorf("第 %d 条事件写入失败: %w", i+1, err)
		}
	}
	return len(rows), nil
}

func applyApprovals(ctx context.Context, f *store.Facade, _ time.Time, raw []byte) (int, error) {
	var rows []contract.Approval
	if err := contract.Unmarshal(raw, &rows); err != nil {
		return 0, fmt.Errorf("approvals.json 反序列化失败: %w", err)
	}
	for i, row := range rows {
		if err := f.PutApproval(ctx, row); err != nil {
			return i, fmt.Errorf("第 %d 条审批写入失败: %w", i+1, err)
		}
	}
	return len(rows), nil
}

func applySettings(ctx context.Context, f *store.Facade, _ time.Time, raw []byte) (int, error) {
	var rows []store.Setting
	if err := contract.Unmarshal(raw, &rows); err != nil {
		return 0, fmt.Errorf("settings.json 反序列化失败: %w", err)
	}
	for i, row := range rows {
		if err := f.PutSetting(ctx, row); err != nil {
			return i, fmt.Errorf("第 %d 条设置写入失败: %w", i+1, err)
		}
	}
	return len(rows), nil
}

// entitySpecs 是完整迁移清单：8 类强类型实体 + Python 全量表中
// 其余 17 类写入 Setting 命名空间的实体。顺序固定，保证报告可复现。
var entitySpecs = []entitySpec{
	{Name: "projects", Apply: applyProjects},
	{Name: "graphs", Apply: applyGraphs},
	{Name: "sessions", Apply: applySessions},
	{Name: "messages", Apply: applyMessages},
	{Name: "task_runs", Apply: applyTaskRuns},
	{Name: "task_events", Apply: applyTaskEvents},
	{Name: "approvals", Apply: applyApprovals},
	{Name: "settings", Apply: applySettings},

	// llm_platforms / llm_platform_models / user_model_usages 等配置表。
	{Name: "platforms", Apply: applySettingRows("platforms")},
	{Name: "models", Apply: applySettingRows("models")},
	{Name: "usage_slots", Apply: applySettingRows("usage_slots")},
	{Name: "agent_bindings", Apply: applySettingRows("agent_bindings")},
	{Name: "usage_logs", Apply: applySettingRows("usage_logs")},
	{Name: "quota_policies", Apply: applySettingRows("quota_policies")},
	{Name: "users", Apply: applySettingRows("users")},

	// 点数账户、流水、兑换码与额度发放活动。
	{Name: "credit_accounts", Apply: applySettingRows("credit_accounts")},
	{Name: "credit_ledger", Apply: applySettingRows("credit_ledger")},
	{Name: "redeem_codes", Apply: applySettingRows("redeem_codes")},
	{Name: "redeem_code_usages", Apply: applySettingRows("redeem_code_usages")},
	{Name: "credit_grant_campaigns", Apply: applySettingRows("credit_grant_campaigns")},

	// Python 全量表的其余表：系统平台密钥、搜索提供商配置、Embedding 选择、
	// 历史用量统计、额度发放领取记录。
	{Name: "sys_platform_keys", Apply: applySettingRows("sys_platform_keys")},
	{Name: "search_provider_user_configs", Apply: applySettingRows("search_provider_user_configs")},
	{Name: "embedding_selections", Apply: applySettingRows("embedding_selections")},
	{Name: "model_usage_stats", Apply: applySettingRows("model_usage_stats")},
	{Name: "credit_grant_recipients", Apply: applySettingRows("credit_grant_recipients")},
}

// requiredEntityNames 返回用户明确要求覆盖的实体名，供契约测试比对。
func requiredEntityNames() []string {
	return []string{
		"platforms", "models", "usage_slots", "agent_bindings", "usage_logs",
		"quota_policies", "users", "credit_accounts", "credit_ledger",
		"redeem_codes", "redeem_code_usages", "credit_grant_campaigns", "settings",
	}
}

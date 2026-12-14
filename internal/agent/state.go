package agent

import (
	"context"

	"github.com/cloudwego/eino/schema"

	"lui-for-all/backend/internal/contract"
)

// runState 是 Eino 图的本地状态，只保存「图恢复所必需的进度」。
// 业务事实来源仍然是 TaskRun / TaskEvent / ExecutionArtifact（AGENTS.md 2.4），
// 检查点只负责让被中断的图从断点继续，不能替代业务落账。
type runState struct {
	History   []*schema.Message `json:"history"`
	Iteration int               `json:"iteration"`
	LLMUsable bool              `json:"llm_usable"`

	// 复合结构统一以 JSON 字节进入检查点：gob 对接口字段要求注册具体动态类型，
	// 而 artifact / 审批项内部是 map[string]any，用 JSON 更稳妥，也能跨版本读取。
	ArtifactsJSON []byte `json:"artifacts_json"`
	CollectedJSON []byte `json:"collected_json"`
	PendingJSON   []byte `json:"pending_json"`
	DecisionsJSON []byte `json:"decisions_json"`
	UIBlocksJSON  []byte `json:"ui_blocks_json"`
	FinalText     string `json:"final_text"`
}

func init() {
	// 检查点持久化要求状态类型显式注册（gob 依赖稳定的类型名）。
	schema.Register[*runState]()
}

func newRunState() *runState { return &runState{} }

// ---------------------------------------------------------------- JSON 复合字段读写

func decodeJSON[T any](raw []byte) []T {
	if len(raw) == 0 {
		return nil
	}
	out := []T{}
	if err := contract.Unmarshal(raw, &out); err != nil {
		// 检查点里的历史字段损坏时不允许静默编造数据，返回空切片并让上层继续，
		// 因为业务事实仍然可以从 TaskRun / 审计记录重建。
		return nil
	}
	return out
}

func encodeJSON[T any](v []T) []byte {
	if v == nil {
		return nil
	}
	raw, err := contract.Marshal(v)
	if err != nil {
		return nil
	}
	return raw
}

func (s *runState) artifacts() []contract.ExecutionArtifact {
	return decodeJSON[contract.ExecutionArtifact](s.ArtifactsJSON)
}

func (s *runState) addArtifact(a contract.ExecutionArtifact) {
	if a.ArtifactID == "" {
		return
	}
	list := append(s.artifacts(), a)
	s.ArtifactsJSON = encodeJSON(list)
}

func (s *runState) collected() []map[string]any {
	return decodeJSON[map[string]any](s.CollectedJSON)
}

func (s *runState) addCollected(v map[string]any) {
	list := append(s.collected(), v)
	s.CollectedJSON = encodeJSON(list)
}

func (s *runState) pending() []PendingWrite {
	return decodeJSON[PendingWrite](s.PendingJSON)
}

func (s *runState) setPending(v []PendingWrite) {
	s.PendingJSON = encodeJSON(v)
}

func (s *runState) decisions() []Decision {
	return decodeJSON[Decision](s.DecisionsJSON)
}

func (s *runState) addDecision(d Decision) {
	list := append(s.decisions(), d)
	s.DecisionsJSON = encodeJSON(list)
}

func (s *runState) setUIBlocks(v []contract.UIBlock) {
	s.UIBlocksJSON = encodeJSON(v)
}

// ---------------------------------------------------------------- 运行上下文

// inputKey 把服务端构造的 Input 注入 context：图状态里不放业务凭据，
// 既避免检查点泄露凭据，也让恢复时可以由调用方重新提供最新凭据。
type inputKey struct{}

func withInput(ctx context.Context, in Input) context.Context {
	return context.WithValue(ctx, inputKey{}, in)
}

func inputFrom(ctx context.Context) (Input, bool) {
	in, ok := ctx.Value(inputKey{}).(Input)
	return in, ok
}

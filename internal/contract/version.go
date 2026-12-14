package contract

import (
	"fmt"
	"time"
)

// BuildStatus 描述图产物的发布状态。
type BuildStatus string

const (
	BuildBuilding    BuildStatus = "building"
	BuildPublished   BuildStatus = "published"
	BuildInvalidated BuildStatus = "invalidated"
)

// EvidenceRef 是契约中保留的证据引用，不允许在落库时被丢弃。
type EvidenceRef struct {
	Type       string  `json:"type"`
	Source     string  `json:"source"`
	Confidence float64 `json:"confidence"`
}

// VersionInfo 是每个版本化契约必须携带的元数据。
// Hash 由内容决定（稳定），ID 全局唯一（每次构建不同），二者职责分离。
type VersionInfo struct {
	ID                string      `json:"id"`
	Hash              string      `json:"hash"`
	Kind              string      `json:"kind"` // "route_map" | "capability_graph"
	SourceFingerprint string      `json:"source_fingerprint"`
	GeneratedAt       time.Time   `json:"generated_at"`
	BuildStatus       BuildStatus `json:"build_status"`
	Confidence        float64     `json:"confidence"`
}

// AliasRecord 显式记录真实身份变化时的迁移、别名或失效关系。
// 禁止静默生成全新身份（AGENTS.md 2.2）。
type AliasRecord struct {
	FromID    string    `json:"from_id"`
	ToID      string    `json:"to_id"`
	Reason    string    `json:"reason"`
	CreatedAt time.Time `json:"created_at"`
}

// ComputeVersion 计算不可变版本：内容哈希 + 全局唯一 ID + 完整元数据。
// 同一来源同一内容重建时 Hash 必须相同；版本 ID 永远不复用。
func ComputeVersion(kind, sourceFingerprint string, payload any, confidence float64, now time.Time) (VersionInfo, error) {
	hash, err := ContentHash(struct {
		Kind    string `json:"kind"`
		Source  string `json:"source"`
		Payload any    `json:"payload"`
	}{Kind: kind, Source: sourceFingerprint, Payload: payload})
	if err != nil {
		return VersionInfo{}, fmt.Errorf("计算契约版本失败: %w", err)
	}
	if confidence < 0 || confidence > 1 {
		return VersionInfo{}, fmt.Errorf("置信度必须在 [0,1] 区间: %v", confidence)
	}
	return VersionInfo{
		ID:                NewID(),
		Hash:              hash,
		Kind:              kind,
		SourceFingerprint: sourceFingerprint,
		GeneratedAt:       now.UTC(),
		BuildStatus:       BuildBuilding,
		Confidence:        confidence,
	}, nil
}

// Validate 校验版本元数据完整性。
func (v VersionInfo) Validate() error {
	if v.ID == "" || len(v.Hash) != 64 || v.Kind == "" || v.SourceFingerprint == "" {
		return fmt.Errorf("版本元数据不完整")
	}
	if v.GeneratedAt.IsZero() {
		return fmt.Errorf("版本缺少生成时间")
	}
	switch v.BuildStatus {
	case BuildBuilding, BuildPublished, BuildInvalidated:
	default:
		return fmt.Errorf("未知构建状态 %q", v.BuildStatus)
	}
	return nil
}

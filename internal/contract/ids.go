package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"uuid"
)

// NewID 返回 Go 1.27 标准库生成的时间有序 UUIDv7。
// UUID 只保证全局唯一；事件排序必须使用 TaskEvent.Seq 单调序号。
func NewID() string {
	return uuid.NewV7().String()
}

// DeterministicID 由稳定的业务字段生成确定性标识。
// 只有「真实身份不变的同一对象」才能用本函数；路径、operationId 等可变字段禁止直接充当长期身份。
func DeterministicID(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x1f")))
	return hex.EncodeToString(sum[:])[:32]
}

// Fingerprint 生成来源指纹（完整 SHA-256）。用于区分不同来源、不同内容的代码库。
func Fingerprint(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x1f")))
	return hex.EncodeToString(sum[:])
}

// ContentHash 对任意契约值计算内容哈希，键顺序无关。
func ContentHash(v any) (string, error) {
	b, err := CanonicalJSON(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// NewRouteID 是 route_id 的唯一生成入口：METHOD:path。
// 路径变化时通过 AliasRecord 显式记录迁移关系，禁止静默生成新身份。
func NewRouteID(method, path string) string {
	return strings.ToUpper(strings.TrimSpace(method)) + ":" + normalizePath(path)
}

func normalizePath(path string) string {
	p := strings.TrimSpace(path)
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if len(p) > 1 && strings.HasSuffix(p, "/") {
		p = strings.TrimSuffix(p, "/")
	}
	return p
}

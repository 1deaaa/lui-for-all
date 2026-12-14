package contract

// 安全等级、权限等级与执行矩阵在本包内只有一份定义。
// Python 版存在两份互相冲突的 ExecutionMatrix，Go 版统一为下面的唯一实现。

// SafetyLevel 描述能力对外部系统的影响面。
// 取值与 Python 版 app/schemas/capability.py::SafetyLevel 逐字一致：
// readonly_safe / readonly_sensitive / soft_write / hard_write / critical。
// 任何增删改都必须同步 API_REFERENCE.md 与前端展示（AGENTS.md 1.2）。
type SafetyLevel string

const (
	SafetyReadonlySafe      SafetyLevel = "readonly_safe"
	SafetyReadonlySensitive SafetyLevel = "readonly_sensitive"
	SafetySoftWrite         SafetyLevel = "soft_write"
	SafetyHardWrite         SafetyLevel = "hard_write"
	SafetyCritical          SafetyLevel = "critical"

	// SafetyReadOnly / SafetyWrite 是历史别名，仅用于兼容 Go 版早期调用方。
	// 新代码必须使用上面的 Python 对齐取值。
	SafetyReadOnly SafetyLevel = SafetyReadonlySafe
	SafetyWrite    SafetyLevel = SafetySoftWrite
)

// PermissionLevel 描述调用者所需的最低权限。
// 取值与 Python 版 app/schemas/capability.py::PermissionLevel 逐字一致：
// public / authenticated / operator / admin / system。
type PermissionLevel string

const (
	PermissionPublic        PermissionLevel = "public"
	PermissionAuthenticated PermissionLevel = "authenticated"
	PermissionOperator      PermissionLevel = "operator"
	PermissionAdmin         PermissionLevel = "admin"
	PermissionSystem        PermissionLevel = "system"

	// PermissionAnonymous 是历史别名（public 的旧名），仅用于兼容早期存储数据。
	PermissionAnonymous PermissionLevel = PermissionPublic
)

// Action 是策略门面的输出。
type Action string

const (
	ActionAllow   Action = "allow"
	ActionConfirm Action = "confirm"
	ActionRedact  Action = "redact"
	ActionBlock   Action = "block"
)

// ExecutionMatrix 是唯一的执行矩阵，对齐 Python 版
// app/policy/execution_matrix.py::default_matrix 与
// app/schemas/policy.py::ExecutionMatrix（soft/hard/critical 统一 CONFIRM）：
// readonly_safe → allow，readonly_sensitive → redact，
// soft_write / hard_write / critical → confirm。
// CRITICAL 的“调用方拒绝”（MCP 全自动通道）由 MCP 前置检查承担，不在矩阵内 BLOCK，
// 否则存量关键业务会直接不可用（执行编排核查 H3）。
var ExecutionMatrix = map[SafetyLevel]Action{
	SafetyReadonlySafe:      ActionAllow,
	SafetyReadonlySensitive: ActionRedact,
	SafetySoftWrite:         ActionConfirm,
	SafetyHardWrite:         ActionConfirm,
	SafetyCritical:          ActionConfirm,
}

// ActionFor 返回指定安全等级的动作；未知等级按最严格处理（fail-closed）。
func ActionFor(level SafetyLevel, readOnly bool) Action {
	if a, ok := ExecutionMatrix[level]; ok {
		return a
	}
	if readOnly {
		return ActionConfirm
	}
	return ActionBlock
}

// IsWrite 判断能力是否会产生外部副作用。
func IsWrite(level SafetyLevel) bool {
	switch level {
	case SafetySoftWrite, SafetyHardWrite, SafetyCritical:
		return true
	default:
		return false
	}
}

// ValidSafetyLevel 校验安全等级合法性。
func ValidSafetyLevel(level SafetyLevel) bool {
	_, ok := ExecutionMatrix[level]
	return ok
}

// RankPermission 返回权限等级的序数，用于最小权限比较。
// public / anonymous 同为最低档 0；system 为最高档 4。
func RankPermission(p PermissionLevel) int {
	switch p {
	case PermissionPublic:
		return 0
	case PermissionAuthenticated:
		return 1
	case PermissionOperator:
		return 2
	case PermissionAdmin:
		return 3
	case PermissionSystem:
		return 4
	default:
		return -1
	}
}

// Package business 补齐此前被裁剪的业务模块：点数账户与差异化计价、兑换码、
// 额度发放活动、用户管理、在线生图。全部状态经 store.Facade 的单一写入口持久化到 WAL。
//
// 金额语义（全包统一，务必遵守）：
//   - 所有金额字段单位均为「微点」（micro-credit），类型为 int64。
//   - CreditScale = 1_000_000，即 1 点 = 1_000_000 微点。
//   - 严禁使用 float 累计金额；配置里的单价是 float，仅在读取配置的边界一次性定点化，
//     之后全部为整数运算（见 credits.go 的 PriceFromConfig / CalculateCost）。
//
// 时间语义：全包时间统一为 UTC，零值 time.Time 表示「不限 / 未设置」。
// 状态语义：active=生效、disabled=禁用、frozen=冻结、revoked=已作废、
//
//	exhausted=次数耗尽、completed=已完成。
package business

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/store"
)

// CreditScale 是金额定点倍率：1 点 = 1_000_000 微点。
const CreditScale int64 = 1_000_000

// stateKey 是业务状态在 WAL 设置表中的唯一键。整个业务域收敛为一份 JSON 文档，
// 使「修改账户 + 记流水 + 记核销记录 + 占用幂等键」能在一次 PutSetting 内原子完成，
// 从根上避免多实体更新出现双写或半写入。
const stateKey = "business:state:v1"

// PriceProvider 按模型 ID 提供该模型在配置里登记的定点化单价。
// 由 httpserver 层用 *matchbox.Manager 适配（读 llm_platform_models 的价格列），
// 测试可注入固定值。业务包本身不硬编码任何单价。
type PriceProvider interface {
	ResolvePrice(modelID int64) (Price, bool)
}

// state 是业务域的完整持久化状态。所有集合都随整份文档一起读写，
// 保证跨实体变更的原子性。字段注释见各自实体定义。
type state struct {
	Users      map[string]*User          `json:"users"`
	Accounts   map[string]*CreditAccount `json:"accounts"`
	Ledger     []*LedgerEntry            `json:"ledger"`
	Batches    map[string]*RedeemBatch   `json:"batches"`
	Codes      map[string]*RedeemCode    `json:"codes"`
	Usages     []*RedeemUsage            `json:"usages"`
	Campaigns  map[string]*Campaign      `json:"campaigns"`
	Recipients []*Recipient              `json:"recipients"`

	// Idempotency 记录已完成写操作的幂等键及其结果快照，用于重放与去重。
	Idempotency map[string]*idemRecord `json:"idempotency"`
}

// idemRecord 是已完成写操作的幂等结果快照。
type idemRecord struct {
	Done        bool      `json:"done"`
	ResultJSON  string    `json:"result_json"`
	CompletedAt time.Time `json:"completed_at"`
}

func newState() *state {
	return &state{
		Users:       map[string]*User{},
		Accounts:    map[string]*CreditAccount{},
		Ledger:      []*LedgerEntry{},
		Batches:     map[string]*RedeemBatch{},
		Codes:       map[string]*RedeemCode{},
		Usages:      []*RedeemUsage{},
		Campaigns:   map[string]*Campaign{},
		Recipients:  []*Recipient{},
		Idempotency: map[string]*idemRecord{},
	}
}

// ensure 补齐反序列化后可能为 nil 的集合，避免写入空指针。
func (s *state) ensure() {
	if s.Users == nil {
		s.Users = map[string]*User{}
	}
	if s.Accounts == nil {
		s.Accounts = map[string]*CreditAccount{}
	}
	if s.Ledger == nil {
		s.Ledger = []*LedgerEntry{}
	}
	if s.Batches == nil {
		s.Batches = map[string]*RedeemBatch{}
	}
	if s.Codes == nil {
		s.Codes = map[string]*RedeemCode{}
	}
	if s.Usages == nil {
		s.Usages = []*RedeemUsage{}
	}
	if s.Campaigns == nil {
		s.Campaigns = map[string]*Campaign{}
	}
	if s.Recipients == nil {
		s.Recipients = []*Recipient{}
	}
	if s.Idempotency == nil {
		s.Idempotency = map[string]*idemRecord{}
	}
}

// accountKey 组装账户在状态表里的唯一键：用户 + 计费范围。
func accountKey(userID, billingScope string) string { return userID + "\x1f" + billingScope }

// Service 是业务域唯一入口。所有写操作都必须经由 mutate（单一写入口 + 幂等键），
// 读操作经由 view，二者共用同一把进程内互斥锁串行化「读-改-写」，与
// store.Facade.SetCapabilityPermission 的 overrideMu 保持一致的并发模型。
type Service struct {
	facade *store.Facade
	prices PriceProvider
	mu     sync.Mutex
	// Now 导出以便测试注入固定时钟（有效期行为需要确定性时间）。默认 UTC 当前时间。
	Now func() time.Time
}

// New 构造业务服务。facade 必须是应用共用的 WAL 门面；prices 为模型单价提供器。
func New(facade *store.Facade, prices PriceProvider) *Service {
	return &Service{
		facade: facade,
		prices: prices,
		Now:    func() time.Time { return time.Now().UTC() },
	}
}

// OpResult 是删除、作废等不返回实体的写操作结果。
type OpResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

// loadState 从 WAL 读取整份业务状态。设置项不存在时返回空状态（首次运行）。
// Value 一律以字符串形式写入：这样经 JSON 往返后仍是字符串，int64 金额不会
// 被 any 解码成 float64 而丢失精度。
func (s *Service) loadState(ctx context.Context) (*state, error) {
	if s == nil || s.facade == nil || s.facade.Engine == nil {
		return nil, fmt.Errorf("业务存储未初始化：缺少 WAL 门面")
	}
	st := newState()
	setting, err := s.facade.GetSetting(ctx, stateKey)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return st, nil
		}
		return nil, fmt.Errorf("读取业务状态失败: %w", err)
	}
	var raw string
	switch v := setting.Value.(type) {
	case string:
		raw = v
	case []byte:
		raw = string(v)
	case nil:
		return st, nil
	default:
		// 兼容历史写入：Value 直接是对象时，重新序列化后再按 state 解码。
		b, e := contract.Marshal(v)
		if e != nil {
			return nil, fmt.Errorf("业务状态归一化失败: %w", e)
		}
		raw = string(b)
	}
	if raw == "" {
		return st, nil
	}
	if err := contract.Unmarshal([]byte(raw), st); err != nil {
		return nil, fmt.Errorf("业务状态解码失败: %w", err)
	}
	st.ensure()
	return st, nil
}

// saveState 把整份状态一次性写回 WAL。这是业务域唯一被允许的写入口，
// 每次变更只调用一次 PutSetting，从设计上杜绝双写。
func (s *Service) saveState(ctx context.Context, st *state) error {
	raw, err := contract.Marshal(st)
	if err != nil {
		return fmt.Errorf("业务状态序列化失败: %w", err)
	}
	return s.facade.PutSetting(ctx, store.Setting{
		Key:       stateKey,
		Value:     string(raw),
		UpdatedAt: s.Now(),
	})
}

// mutate 是全部写操作的单一入口：读状态 → 查幂等键 → 应用变更 → 记录幂等结果 →
// 一次 PutSetting 写回。fn 返回错误时不写回，保证原子性。
// idempotencyKey 为空时不做幂等记录（仅用于纯追加类且自身已去重的场景）。
func mutate[T any](s *Service, ctx context.Context, idempotencyKey string, fn func(*state) (T, error)) (T, error) {
	var zero T
	if s == nil || s.facade == nil || s.facade.Engine == nil {
		return zero, fmt.Errorf("业务存储未初始化：缺少 WAL 门面")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	st, err := s.loadState(ctx)
	if err != nil {
		return zero, err
	}
	if idempotencyKey != "" {
		if rec, ok := st.Idempotency[idempotencyKey]; ok && rec.Done {
			// 幂等重放：直接返回首次写入的结果快照，不再执行 fn，也不再落账。
			var cached T
			if err := contract.Unmarshal([]byte(rec.ResultJSON), &cached); err != nil {
				return zero, fmt.Errorf("幂等结果解码失败: %w", err)
			}
			return cached, nil
		}
	}

	result, err := fn(st)
	if err != nil {
		return zero, err
	}
	if idempotencyKey != "" {
		b, err := contract.Marshal(result)
		if err != nil {
			return zero, fmt.Errorf("幂等结果序列化失败: %w", err)
		}
		st.Idempotency[idempotencyKey] = &idemRecord{
			Done: true, ResultJSON: string(b), CompletedAt: s.Now(),
		}
	}
	if err := s.saveState(ctx, st); err != nil {
		return zero, err
	}
	return result, nil
}

// view 是只读查询入口，与写操作共用互斥锁，保证读到的是一次完整快照。
func view[T any](s *Service, ctx context.Context, fn func(*state) (T, error)) (T, error) {
	var zero T
	if s == nil || s.facade == nil || s.facade.Engine == nil {
		return zero, fmt.Errorf("业务存储未初始化：缺少 WAL 门面")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.loadState(ctx)
	if err != nil {
		return zero, err
	}
	return fn(st)
}

// idemKey 归一化幂等键：显式键加操作前缀；为空时生成一次性键，
// 避免把两次合法的同参写操作（如连续两次同额充值）误判为重放。
// 前缀隔离避免不同操作复用同一个客户端键时互相污染结果。
// 仅「兑换码核销」等需要「同一业务键重复请求只生效一次」的操作，
// 由各自方法在未提供显式键时派生确定性键（见 redeem.go）。
func idemKey(prefix, provided string) string {
	if provided != "" {
		return prefix + ":" + provided
	}
	return prefix + ":" + contract.NewID()
}

// clone 用 JSON 往返做深拷贝，避免返回内部指针后被外部改动污染状态。
func clone[T any](v T) T {
	b, err := contract.Marshal(v)
	if err != nil {
		return v
	}
	var out T
	if err := contract.Unmarshal(b, &out); err != nil {
		return v
	}
	return out
}

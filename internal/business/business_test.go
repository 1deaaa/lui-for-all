package business

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"lui-for-all/backend/internal/store"
	"lui-for-all/backend/internal/store/memory"
)

// ---------------------------------------------------------------- 测试脚手架

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

type staticPrices struct {
	p  Price
	ok bool
}

func (s staticPrices) ResolvePrice(modelID int64) (Price, bool) { return s.p, s.ok }

func newTestService(t *testing.T, price Price) (*Service, *fakeClock) {
	t.Helper()
	facade := store.New(memory.New())
	clk := &fakeClock{t: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	svc := New(facade, staticPrices{p: price, ok: true})
	svc.Now = clk.Now
	return svc, clk
}

func mustUser(t *testing.T, svc *Service, username string) User {
	t.Helper()
	created, err := svc.CreateUser(context.Background(), CreateUserRequest{Username: username, Role: RoleUser})
	if err != nil {
		t.Fatalf("创建用户 %s 失败: %v", username, err)
	}
	return created.User
}

// ---------------------------------------------------------------- 定点计价纯函数

func TestPriceFromConfigAndCalculateCost(t *testing.T) {
	// 配置价：输入 2 点/百万、缓存 0.5 点/百万、输出 4 点/百万。
	p := PriceFromConfig(2.0, 0.5, 4.0)
	if p.InputPerMillion != 2_000_000 || p.CachedInputPerMillion != 500_000 || p.OutputPerMillion != 4_000_000 {
		t.Fatalf("定点化单价错误: %+v", p)
	}
	// 未配置缓存价时回退到输入价。
	fallback := PriceFromConfig(2.0, 0, 4.0)
	if fallback.CachedInputPerMillion != fallback.InputPerMillion {
		t.Fatalf("缓存价未回退到输入价: %+v", fallback)
	}

	// 100 万输入（其中 25 万命中缓存）+ 50 万输出。
	u := TokenUsage{InputTokens: 1_000_000, CachedTokens: 250_000, OutputTokens: 500_000}
	cost := CalculateCost(p, u)
	// 未命中 75 万×2 + 命中 25 万×0.5 + 输出 50 万×4 = 1.5+0.125+2 = 3.625 点 = 3_625_000 微点。
	if cost != 3_625_000 {
		t.Fatalf("差异化计价错误，期望 3_625_000 微点，实际 %d", cost)
	}
	// 若把缓存当普通输入收费会得到 4_000_000，借此验证三段单价确实被区分。
	flat := Price{InputPerMillion: 2_000_000, CachedInputPerMillion: 2_000_000, OutputPerMillion: 4_000_000}
	if CalculateCost(flat, u) != 4_000_000 {
		t.Fatalf("平坦计价基准错误")
	}
	// 缓存数超过输入数时被夹到输入数。
	if got := CalculateCost(p, TokenUsage{InputTokens: 10, CachedTokens: 999, OutputTokens: 0}); got < 0 {
		t.Fatalf("负消耗: %d", got)
	}
}

func TestSizeToAspectRatio(t *testing.T) {
	cases := map[string]string{
		"1024x1024": "1:1",
		"1536x1024": "3:2",
		"1920x1080": "16:9",
		"1080x1920": "9:16",
		"800x600":   "4:3",
		"600x800":   "3:4",
	}
	for size, want := range cases {
		if got := sizeToAspectRatio(size); got != want {
			t.Errorf("尺寸 %s 期望宽高比 %s，实际 %s", size, want, got)
		}
	}
}

// ---------------------------------------------------------------- 账户流水

func TestAccountLedgerAndDifferentialCharge(t *testing.T) {
	price := Price{InputPerMillion: 2_000_000, CachedInputPerMillion: 500_000, OutputPerMillion: 4_000_000}
	svc, _ := newTestService(t, price)
	ctx := context.Background()
	u := mustUser(t, svc, "alice")

	// 充值 10 点。
	acc, err := svc.Recharge(ctx, RechargeRequest{UserID: u.ID, AmountPoints: 10, Operator: "admin"})
	if err != nil {
		t.Fatalf("充值失败: %v", err)
	}
	if acc.BalanceMicro != 10_000_000 {
		t.Fatalf("充值后余额错误: %d", acc.BalanceMicro)
	}
	if acc.TotalGrantedMicro != 10_000_000 {
		t.Fatalf("累计发放错误: %d", acc.TotalGrantedMicro)
	}

	// 差异化扣费。
	charge, err := svc.Charge(ctx, ChargeRequest{
		UserID: u.ID, ModelID: 7,
		Usage: TokenUsage{InputTokens: 1_000_000, CachedTokens: 250_000, OutputTokens: 500_000},
	})
	if err != nil {
		t.Fatalf("扣费失败: %v", err)
	}
	if charge.CostMicro != 3_625_000 {
		t.Fatalf("扣费金额错误: %d", charge.CostMicro)
	}
	if charge.BalanceMicro != 6_375_000 {
		t.Fatalf("扣费后余额错误: %d", charge.BalanceMicro)
	}
	if charge.TotalUsedMicro != 3_625_000 {
		t.Fatalf("累计消耗错误: %d", charge.TotalUsedMicro)
	}

	// 流水：充值 + 扣费两条，按时间倒序。
	ledger, err := svc.ListLedger(ctx, LedgerQuery{UserID: u.ID})
	if err != nil {
		t.Fatalf("查询流水失败: %v", err)
	}
	if len(ledger) != 2 {
		t.Fatalf("流水条数错误，期望 2，实际 %d", len(ledger))
	}
	reasons := map[string]bool{}
	for _, e := range ledger {
		reasons[e.ReasonType] = true
		if e.UserID != u.ID {
			t.Fatalf("流水用户不匹配")
		}
	}
	if !reasons[ReasonRecharge] || !reasons[ReasonConsume] {
		t.Fatalf("流水缺少充值/扣费记录: %+v", reasons)
	}
}

func TestFreezeUnfreezeConfirmLifecycle(t *testing.T) {
	svc, _ := newTestService(t, Price{})
	ctx := context.Background()
	u := mustUser(t, svc, "bob")
	if _, err := svc.Recharge(ctx, RechargeRequest{UserID: u.ID, AmountPoints: 10}); err != nil {
		t.Fatalf("充值失败: %v", err)
	}

	// 冻结 4 点：可用 6、冻结 4、总额不变。
	f, err := svc.Freeze(ctx, FreezeRequest{UserID: u.ID, AmountPoints: 4})
	if err != nil {
		t.Fatalf("冻结失败: %v", err)
	}
	if f.BalanceMicro != 6_000_000 || f.FrozenMicro != 4_000_000 {
		t.Fatalf("冻结后金额错误: 可用 %d 冻结 %d", f.BalanceMicro, f.FrozenMicro)
	}

	// 解冻 1 点：可用 7、冻结 3。
	uf, err := svc.Unfreeze(ctx, FreezeRequest{UserID: u.ID, AmountPoints: 1})
	if err != nil {
		t.Fatalf("解冻失败: %v", err)
	}
	if uf.BalanceMicro != 7_000_000 || uf.FrozenMicro != 3_000_000 {
		t.Fatalf("解冻后金额错误: 可用 %d 冻结 %d", uf.BalanceMicro, uf.FrozenMicro)
	}

	// 确认冻结 3 点：冻结清零、可用保持 7、累计消耗 3。
	cf, err := svc.ConfirmFreeze(ctx, FreezeRequest{UserID: u.ID, AmountPoints: 3})
	if err != nil {
		t.Fatalf("确认冻结失败: %v", err)
	}
	if cf.BalanceMicro != 7_000_000 || cf.FrozenMicro != 0 || cf.TotalUsedMicro != 3_000_000 {
		t.Fatalf("确认冻结后金额错误: %+v", cf.CreditAccount)
	}

	// 余额不足时冻结应被拒绝。
	if _, err := svc.Freeze(ctx, FreezeRequest{UserID: u.ID, AmountPoints: 100}); err == nil {
		t.Fatalf("余额不足的冻结应当失败")
	}
}

func TestAdjustAndAccountStatus(t *testing.T) {
	svc, _ := newTestService(t, Price{})
	ctx := context.Background()
	u := mustUser(t, svc, "carol")
	if _, err := svc.Recharge(ctx, RechargeRequest{UserID: u.ID, AmountPoints: 5}); err != nil {
		t.Fatal(err)
	}
	adj, err := svc.Adjust(ctx, AdjustRequest{UserID: u.ID, DeltaPoints: -2, Operator: "admin"})
	if err != nil {
		t.Fatalf("手工扣减失败: %v", err)
	}
	if adj.BalanceMicro != 3_000_000 {
		t.Fatalf("手工扣减后余额错误: %d", adj.BalanceMicro)
	}
	if _, err := svc.Adjust(ctx, AdjustRequest{UserID: u.ID, DeltaPoints: -100}); err == nil {
		t.Fatalf("扣减超过余额应当失败")
	}
	// 账户冻结后充值被拒绝。
	if _, err := svc.SetAccountStatus(ctx, SetAccountStatusRequest{UserID: u.ID, Status: StatusFrozen}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Recharge(ctx, RechargeRequest{UserID: u.ID, AmountPoints: 1}); err == nil {
		t.Fatalf("冻结账户充值应当失败")
	}
	if _, err := svc.SetAccountStatus(ctx, SetAccountStatusRequest{UserID: u.ID, Status: StatusActive}); err != nil {
		t.Fatal(err)
	}
}

// ---------------------------------------------------------------- 兑换码核销幂等

func TestRedeemCodeIdempotency(t *testing.T) {
	svc, _ := newTestService(t, Price{})
	ctx := context.Background()
	u := mustUser(t, svc, "dave")

	gen, err := svc.GenerateRedeemCodes(ctx, GenerateCodesRequest{
		CodeType: CodeTypeSingle, DenominationPoints: 5, Count: 1,
	})
	if err != nil {
		t.Fatalf("生成兑换码失败: %v", err)
	}
	code := gen.Codes[0].Code

	// 首次核销成功，入账 5 点。
	r1, err := svc.Redeem(ctx, RedeemRequest{UserID: u.ID, Code: code})
	if err != nil {
		t.Fatalf("首次核销失败: %v", err)
	}
	if !r1.Success || r1.NewBalanceMicro != 5_000_000 {
		t.Fatalf("首次核销结果错误: %+v", r1)
	}

	// 同一码 + 同一用户重复请求（不提供显式幂等键）：命中确定性幂等键，
	// 返回首次结果快照，余额不再变动。
	r2, err := svc.Redeem(ctx, RedeemRequest{UserID: u.ID, Code: code})
	if err != nil {
		t.Fatalf("幂等重放失败: %v", err)
	}
	if r2.UsageID != r1.UsageID || r2.NewBalanceMicro != 5_000_000 {
		t.Fatalf("幂等重放返回了新结果或改动了余额: %+v", r2)
	}

	// 换一个显式幂等键再请求同一码：被「(code,user) 唯一」校验拒绝。
	if _, err := svc.Redeem(ctx, RedeemRequest{UserID: u.ID, Code: code, IdempotencyKey: "another-attempt"}); err == nil {
		t.Fatalf("换幂等键重复核销应当失败")
	}

	// 校验：账户只入账一次，使用记录只有一条，single 码已耗尽。
	acc, err := svc.GetAccount(ctx, u.ID, "")
	if err != nil || acc.BalanceMicro != 5_000_000 {
		t.Fatalf("账户余额应仍为 5 点: %+v err=%v", acc.CreditAccount, err)
	}
	usages, err := svc.ListRedeemUsages(ctx, RedeemUsageQuery{UserID: u.ID})
	if err != nil || len(usages) != 1 {
		t.Fatalf("使用记录应恰好 1 条: len=%d err=%v", len(usages), err)
	}
	detail, err := svc.GetRedeemCodeDetail(ctx, code)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Status != StatusExhausted || detail.RedemptionCount != 1 {
		t.Fatalf("single 码应已耗尽: %+v", detail.RedeemCode)
	}
}

func TestRedeemLimitedPerUserAndValidity(t *testing.T) {
	svc, clk := newTestService(t, Price{})
	ctx := context.Background()
	u1 := mustUser(t, svc, "eve")
	u2 := mustUser(t, svc, "frank")

	// limited：全局 2 次、每用户 1 次，有效期覆盖当前时刻。
	gen, err := svc.GenerateRedeemCodes(ctx, GenerateCodesRequest{
		CodeType: CodeTypeLimited, DenominationPoints: 3, Count: 1, MaxRedemptions: 2,
		ValidFrom: clk.Now().Add(-time.Hour), ValidUntil: clk.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("生成 limited 码失败: %v", err)
	}
	code := gen.Codes[0].Code
	if _, err := svc.Redeem(ctx, RedeemRequest{UserID: u1.ID, Code: code}); err != nil {
		t.Fatalf("用户1核销失败: %v", err)
	}
	if _, err := svc.Redeem(ctx, RedeemRequest{UserID: u2.ID, Code: code}); err != nil {
		t.Fatalf("用户2核销失败: %v", err)
	}
	// u1 第二次核销（不同显式键）触发「每用户限领」。
	if _, err := svc.Redeem(ctx, RedeemRequest{UserID: u1.ID, Code: code, IdempotencyKey: "x"}); err == nil {
		t.Fatalf("同一用户二次核销应被限领拒绝")
	}
	// 全局次数已耗尽，第三个用户应被拒绝。
	u3 := mustUser(t, svc, "grace")
	if _, err := svc.Redeem(ctx, RedeemRequest{UserID: u3.ID, Code: code}); err == nil {
		t.Fatalf("全局次数耗尽后应拒绝")
	}

	// 有效期校验：过期码不可兑换。
	expired, err := svc.GenerateRedeemCodes(ctx, GenerateCodesRequest{
		CodeType: CodeTypePerUser, DenominationPoints: 1, Count: 1,
		ValidFrom: clk.Now().Add(-2 * time.Hour), ValidUntil: clk.Now().Add(-time.Hour),
	})
	if err != nil {
		t.Fatalf("生成过期码失败: %v", err)
	}
	v, err := svc.ValidateRedeemCode(ctx, u1.ID, expired.Codes[0].Code)
	if err != nil || v.Redeemable {
		t.Fatalf("过期码应校验为不可兑换: %+v err=%v", v, err)
	}
	if _, err := svc.Redeem(ctx, RedeemRequest{UserID: u1.ID, Code: expired.Codes[0].Code}); err == nil {
		t.Fatalf("过期码核销应失败")
	}
}

func TestRedeemCustomCodeUniqueness(t *testing.T) {
	svc, _ := newTestService(t, Price{})
	ctx := context.Background()
	_, err := svc.GenerateRedeemCodes(ctx, GenerateCodesRequest{
		CodeType: CodeTypeSingle, DenominationPoints: 1, CustomCodes: []string{"MY-CODE-001"},
	})
	if err != nil {
		t.Fatalf("自定义码生成失败: %v", err)
	}
	if _, err := svc.GenerateRedeemCodes(ctx, GenerateCodesRequest{
		CodeType: CodeTypeSingle, DenominationPoints: 1, CustomCodes: []string{"MY-CODE-001"},
	}); err == nil {
		t.Fatalf("重复自定义码应被拒绝")
	}
	// 批次记录已建立并计入码数。
	batches, err := svc.ListBatches(ctx)
	if err != nil || len(batches) != 1 || batches[0].CodeCount != 1 {
		t.Fatalf("批次统计错误: %+v err=%v", batches, err)
	}
}

// ---------------------------------------------------------------- 活动限领

func TestCampaignPerUserLimitAndValidity(t *testing.T) {
	svc, clk := newTestService(t, Price{})
	ctx := context.Background()
	u := mustUser(t, svc, "helen")

	created, err := svc.CreateCampaign(ctx, CreateCampaignRequest{
		CreditAmountPoints: 3, GrantScope: GrantScopeFuture, PerUserLimit: 1,
		ValidFrom: clk.Now().Add(-time.Hour), ValidUntil: clk.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("创建活动失败: %v", err)
	}
	cid := created.Campaign.ID

	// 首次领取（带固定幂等键）成功，入账 3 点。
	out, err := svc.ClaimCampaign(ctx, ClaimRequest{CampaignID: cid, UserID: u.ID, IdempotencyKey: "fixed-key"})
	if err != nil {
		t.Fatalf("首次领取失败: %v", err)
	}
	if out.BalanceAfterMicro != 3_000_000 {
		t.Fatalf("领取后余额错误: %+v", out)
	}
	// 相同幂等键重放：返回首次结果快照，不重复入账。
	replay, err := svc.ClaimCampaign(ctx, ClaimRequest{CampaignID: cid, UserID: u.ID, IdempotencyKey: "fixed-key"})
	if err != nil || replay.BalanceAfterMicro != out.BalanceAfterMicro {
		t.Fatalf("幂等重放结果不一致: %+v err=%v", replay, err)
	}
	// 换幂等键再领取：触发「每用户限领」被拒绝。
	if _, err := svc.ClaimCampaign(ctx, ClaimRequest{CampaignID: cid, UserID: u.ID, IdempotencyKey: "second"}); err == nil {
		t.Fatalf("重复领取应被限领拒绝")
	}
	// 领取记录只有 1 条，余额只入账一次。
	recs, err := svc.ListRecipients(ctx, cid)
	if err != nil || len(recs) != 1 {
		t.Fatalf("领取记录应恰好 1 条: len=%d err=%v", len(recs), err)
	}
	acc, _ := svc.GetAccount(ctx, u.ID, "")
	if acc.BalanceMicro != 3_000_000 {
		t.Fatalf("限领后余额应仍为 3 点: %d", acc.BalanceMicro)
	}

	// 有效期外活动不可领取。
	expired, err := svc.CreateCampaign(ctx, CreateCampaignRequest{
		CreditAmountPoints: 1, GrantScope: GrantScopeFuture,
		ValidFrom: clk.Now().Add(-3 * time.Hour), ValidUntil: clk.Now().Add(-time.Hour),
	})
	if err != nil {
		t.Fatalf("创建过期活动失败: %v", err)
	}
	if _, err := svc.ClaimCampaign(ctx, ClaimRequest{CampaignID: expired.Campaign.ID, UserID: u.ID}); err == nil {
		t.Fatalf("过期活动领取应失败")
	}
}

func TestCampaignMaxRecipientsAndFutureSignupGrant(t *testing.T) {
	svc, _ := newTestService(t, Price{})
	ctx := context.Background()

	// 先建一个「总限领 1 人」的未来注册活动，再创建用户，验证 CreateUser 自动补发。
	created, err := svc.CreateCampaign(ctx, CreateCampaignRequest{
		CreditAmountPoints: 2, GrantScope: GrantScopeFuture, MaxRecipients: 1,
	})
	if err != nil {
		t.Fatalf("创建活动失败: %v", err)
	}
	u1, err := svc.CreateUser(ctx, CreateUserRequest{Username: "ivan"})
	if err != nil {
		t.Fatalf("创建用户失败: %v", err)
	}
	if len(u1.Grants) != 1 {
		t.Fatalf("首个新用户应自动获得 1 次发放: %+v", u1.Grants)
	}
	acc1, _ := svc.GetAccount(ctx, u1.User.ID, "")
	if acc1.BalanceMicro != 2_000_000 {
		t.Fatalf("新用户应自动获得 2 点: %d", acc1.BalanceMicro)
	}

	// 第二个用户受总限领约束，不再获得该活动额度。
	u2, err := svc.CreateUser(ctx, CreateUserRequest{Username: "judy"})
	if err != nil {
		t.Fatal(err)
	}
	if len(u2.Grants) != 0 {
		t.Fatalf("总限领已满，第二个用户不应获得发放: %+v", u2.Grants)
	}
	acc2, _ := svc.GetAccount(ctx, u2.User.ID, "")
	if acc2.BalanceMicro != 0 {
		t.Fatalf("总限领已满，第二个用户余额应为 0: %d", acc2.BalanceMicro)
	}

	// 撤销活动。
	if _, err := svc.RevokeCampaign(ctx, created.Campaign.ID, ""); err != nil {
		t.Fatalf("撤销活动失败: %v", err)
	}
	view, err := svc.GetCampaign(ctx, created.Campaign.ID)
	if err != nil || view.Status != StatusRevoked {
		t.Fatalf("活动状态应为 revoked: %+v err=%v", view.Campaign, err)
	}
}

func TestCampaignCurrentUsersImmediateGrant(t *testing.T) {
	svc, _ := newTestService(t, Price{})
	ctx := context.Background()
	u1 := mustUser(t, svc, "ken")
	u2 := mustUser(t, svc, "leo")

	out, err := svc.CreateCampaign(ctx, CreateCampaignRequest{
		CreditAmountPoints: 1, GrantScope: GrantScopeCurrent, UserIDs: []string{u1.ID, u2.ID},
	})
	if err != nil {
		t.Fatalf("创建即时活动失败: %v", err)
	}
	if out.Campaign.Status != StatusCompleted || out.GrantedCount != 2 {
		t.Fatalf("即时发放结果错误: %+v", out)
	}
	for _, u := range []User{u1, u2} {
		acc, _ := svc.GetAccount(ctx, u.ID, "")
		if acc.BalanceMicro != 1_000_000 {
			t.Fatalf("用户 %s 未获得 1 点: %d", u.Username, acc.BalanceMicro)
		}
	}
}

// ---------------------------------------------------------------- 用户 CRUD

func TestUserCRUD(t *testing.T) {
	svc, _ := newTestService(t, Price{})
	ctx := context.Background()

	created, err := svc.CreateUser(ctx, CreateUserRequest{
		Username: "mike", DisplayName: "Mike", Role: RoleAdmin, BillingScope: ScopeSysPaid,
	})
	if err != nil {
		t.Fatalf("创建用户失败: %v", err)
	}
	if created.User.Status != StatusActive || created.User.Role != RoleAdmin {
		t.Fatalf("用户初始状态/角色错误: %+v", created.User)
	}
	if created.Account.UserID != created.User.ID {
		t.Fatalf("未同步建立额度账户（额度归属）")
	}

	// 用户名唯一。
	if _, err := svc.CreateUser(ctx, CreateUserRequest{Username: "mike"}); err == nil {
		t.Fatalf("重复用户名应被拒绝")
	}
	// 非法角色。
	if _, err := svc.CreateUser(ctx, CreateUserRequest{Username: "bad", Role: "root"}); err == nil {
		t.Fatalf("非法角色应被拒绝")
	}

	got, err := svc.GetUser(ctx, created.User.ID)
	if err != nil || got.Username != "mike" {
		t.Fatalf("读取用户失败: %+v err=%v", got, err)
	}

	list, err := svc.ListUsers(ctx, UserQuery{Role: RoleAdmin})
	if err != nil || len(list) != 1 {
		t.Fatalf("按角色过滤列表错误: len=%d err=%v", len(list), err)
	}

	newName := "Michael"
	updated, err := svc.UpdateUser(ctx, created.User.ID, UpdateUserRequest{DisplayName: &newName, Role: ptrRole(RoleUser)})
	if err != nil || updated.DisplayName != "Michael" || updated.Role != RoleUser {
		t.Fatalf("更新用户失败: %+v err=%v", updated, err)
	}

	// 禁用：领活动/兑换应被 assertUserUsable 拒绝。
	disabled, err := svc.SetUserStatus(ctx, created.User.ID, SetUserStatusRequest{Status: StatusDisabled})
	if err != nil || disabled.Status != StatusDisabled {
		t.Fatalf("禁用用户失败: %+v err=%v", disabled, err)
	}
	camp, _ := svc.CreateCampaign(ctx, CreateCampaignRequest{CreditAmountPoints: 1, GrantScope: GrantScopeFuture})
	if _, err := svc.ClaimCampaign(ctx, ClaimRequest{CampaignID: camp.Campaign.ID, UserID: created.User.ID}); err == nil {
		t.Fatalf("禁用用户不应能领取活动")
	}
	if _, err := svc.SetUserStatus(ctx, created.User.ID, SetUserStatusRequest{Status: StatusActive}); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.DeleteUser(ctx, created.User.ID, ""); err != nil {
		t.Fatalf("删除用户失败: %v", err)
	}
	if _, err := svc.GetUser(ctx, created.User.ID); err == nil {
		t.Fatalf("删除后仍能读取用户")
	}
}

func ptrRole(r string) *string { return &r }

// ---------------------------------------------------------------- 六条生图协议（httptest 假上游）

var testImageBytes = []byte("fake-image-bytes-for-test")

type capturedReq struct {
	method string
	header http.Header
	body   []byte
}

func TestImageSixProtocols(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString(testImageBytes)

	var (
		capMu    sync.Mutex
		captured = map[string]capturedReq{}
	)
	record := func(r *http.Request, body []byte) {
		capMu.Lock()
		defer capMu.Unlock()
		captured[r.URL.Path] = capturedReq{method: r.Method, header: r.Header.Clone(), body: append([]byte(nil), body...)}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		record(r, body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/download.png" || r.URL.Path == "/img.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(testImageBytes)
		case strings.HasSuffix(r.URL.Path, "/images/generations"):
			_, _ = w.Write([]byte(`{"data":[{"b64_json":"` + b64 + `","revised_prompt":"rev-openai"}]}`))
		case strings.HasSuffix(r.URL.Path, "/images/edits"):
			_, _ = w.Write([]byte(`{"data":[{"b64_json":"` + b64 + `","revised_prompt":"rev-edit"}]}`))
		case strings.HasSuffix(r.URL.Path, "/responses"):
			_, _ = w.Write([]byte(`{"output":[{"type":"image_generation_call","result":"` + b64 + `","revised_prompt":"rev-resp"}]}`))
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"![img](data:image/png;base64,` + b64 + `)","revised_prompt":"rev-chat"}}]}`))
		case strings.HasSuffix(r.URL.Path, "/interactions"):
			_, _ = w.Write([]byte(`{"outputs":[{"type":"image","mime_type":"image/png","data":"` + b64 + `"}]}`))
		case strings.HasSuffix(r.URL.Path, ":generateContent"):
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"inline_data":{"mime_type":"image/png","data":"` + b64 + `"}}]}}]}`))
		default:
			http.Error(w, "unknown path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	gen := NewGenerator(srv.Client())
	ctx := context.Background()
	cases := []struct {
		name     string
		basePath string
		protocol ImageProtocol
		wantPath string
	}{
		{"openai_images", "/v1", ProtocolOpenAIImages, "/v1/images/generations"},
		{"openai_responses_image", "/v1", ProtocolOpenAIResponsesImage, "/v1/responses"},
		{"openai_chat_image", "/v1", ProtocolOpenAIChatImage, "/v1/chat/completions"},
		{"xai_images", "/v1", ProtocolXAIImages, "/v1/images/generations"},
		{"gemini_interactions", "/v1beta", ProtocolGeminiInteractions, "/v1beta/interactions"},
		{"gemini_generate_content", "/v1beta", ProtocolGeminiGenerateContent, "/v1beta/models/gemini-test:generateContent"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := ImageConfig{
				BaseURL: srv.URL + tc.basePath, APIKey: "test-key", ModelName: "gemini-test",
				Protocol: tc.protocol, HTTPClient: srv.Client(),
			}
			out, err := gen.Generate(ctx, cfg, ImageRequest{Prompt: "一只猫", Size: "1536x1024"})
			if err != nil {
				t.Fatalf("生图失败: %v", err)
			}
			if out.Base64 != b64 {
				t.Fatalf("返回图片字节不符")
			}
			if out.Provider != string(tc.protocol) {
				t.Fatalf("provider 错误: %s", out.Provider)
			}
			if out.MIMEType != "image/png" {
				t.Fatalf("mime 错误: %s", out.MIMEType)
			}
			if out.AspectRatio != "3:2" || out.Size != "1536x1024" {
				t.Fatalf("尺寸/宽高比错误: %s %s", out.Size, out.AspectRatio)
			}
			capMu.Lock()
			req, ok := captured[tc.wantPath]
			capMu.Unlock()
			if !ok {
				t.Fatalf("未请求到预期端点 %s", tc.wantPath)
			}
			if req.method != http.MethodPost {
				t.Fatalf("应为 POST，实际 %s", req.method)
			}
			// 鉴权头：Gemini 用 x-goog-api-key，其余用 Bearer。
			if tc.protocol == ProtocolGeminiInteractions || tc.protocol == ProtocolGeminiGenerateContent {
				if req.header.Get("x-goog-api-key") != "test-key" {
					t.Fatalf("Gemini 缺少 x-goog-api-key")
				}
			} else if req.header.Get("Authorization") != "Bearer test-key" {
				t.Fatalf("缺少 Bearer 鉴权")
			}
		})
	}
}

func TestImageReferenceDataURIAndURL(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString(testImageBytes)
	refB64 := base64.StdEncoding.EncodeToString([]byte("reference-image"))

	var (
		capMu      sync.Mutex
		chatBodies [][]byte
		downloads  int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ref.png" {
			capMu.Lock()
			downloads++
			capMu.Unlock()
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("reference-image"))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			body, _ := io.ReadAll(r.Body)
			capMu.Lock()
			chatBodies = append(chatBodies, body)
			capMu.Unlock()
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"![img](data:image/png;base64,` + b64 + `)"}}]}`))
			return
		}
		http.Error(w, "unknown", http.StatusNotFound)
	}))
	defer srv.Close()

	gen := NewGenerator(srv.Client())
	ctx := context.Background()
	cfg := ImageConfig{
		BaseURL: srv.URL + "/v1", APIKey: "k", ModelName: "chat-image",
		Protocol: ProtocolOpenAIChatImage, HTTPClient: srv.Client(),
	}

	// data-URI 参考图 + URL 参考图（自动下载）。
	req := ImageRequest{
		Prompt: "合并两张参考图", Size: "1024x1024",
		RawReferences: []string{
			"data:image/png;base64," + refB64,
			srv.URL + "/ref.png",
		},
	}
	out, err := gen.Generate(ctx, cfg, req)
	if err != nil {
		t.Fatalf("带参考图生图失败: %v", err)
	}
	if out.Base64 != b64 {
		t.Fatalf("返回图片不符")
	}
	capMu.Lock()
	defer capMu.Unlock()
	if downloads != 1 {
		t.Fatalf("URL 参考图应被下载一次，实际 %d", downloads)
	}
	if len(chatBodies) != 1 {
		t.Fatalf("chat 请求数错误: %d", len(chatBodies))
	}
	var payload map[string]any
	if err := json.Unmarshal(chatBodies[0], &payload); err != nil {
		t.Fatalf("请求体不是 JSON: %v", err)
	}
	bodyStr := string(chatBodies[0])
	if !strings.Contains(bodyStr, "data:image/png;base64,"+refB64) {
		t.Fatalf("data-URI 参考图未进入请求")
	}
	// 下载的 jpeg 参考图应以 image/jpeg data-URI 形式出现。
	if !strings.Contains(bodyStr, "data:image/jpeg;base64,") {
		t.Fatalf("URL 参考图未按 image/jpeg 下载并内联")
	}
}

func TestImageOpenAIEditWithReferenceAndErrors(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString(testImageBytes)
	var gotMultipart bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/images/edits") {
			gotMultipart = strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data")
			_, _ = w.Write([]byte(`{"data":[{"b64_json":"` + b64 + `"}]}`))
			return
		}
		http.Error(w, `{"error":{"message":"bad"}}`, http.StatusBadRequest)
	}))
	defer srv.Close()

	gen := NewGenerator(srv.Client())
	ctx := context.Background()
	cfg := ImageConfig{
		BaseURL: srv.URL + "/v1", APIKey: "k", ModelName: "gpt-image",
		Protocol: ProtocolOpenAIImages, HTTPClient: srv.Client(),
	}
	out, err := gen.Generate(ctx, cfg, ImageRequest{
		Prompt: "编辑", References: []ImageReference{{Data: []byte("ref"), MIMEType: "image/png"}},
	})
	if err != nil {
		t.Fatalf("edits 生图失败: %v", err)
	}
	if out.Base64 != b64 || !gotMultipart {
		t.Fatalf("edits 未走 multipart 或结果错误: multipart=%v", gotMultipart)
	}

	// 空提示词与非法尺寸。
	if _, err := gen.Generate(ctx, cfg, ImageRequest{Prompt: "  "}); err == nil {
		t.Fatalf("空提示词应失败")
	}
	if _, err := gen.Generate(ctx, cfg, ImageRequest{Prompt: "x", Size: "abc"}); err == nil {
		t.Fatalf("非法尺寸应失败")
	}

	// 上游返回非 2xx 时错误应包含紧凑信息。
	badCfg := ImageConfig{
		BaseURL: srv.URL + "/v1", APIKey: "k", ModelName: "m",
		Protocol: ProtocolOpenAIImages, HTTPClient: srv.Client(),
		Extra: map[string]any{"generation_endpoint": srv.URL + "/v1/fail"},
	}
	if _, err := gen.Generate(ctx, badCfg, ImageRequest{Prompt: "x"}); err == nil || !strings.Contains(err.Error(), "bad") {
		t.Fatalf("非 2xx 错误处理不完整: %v", err)
	}
}

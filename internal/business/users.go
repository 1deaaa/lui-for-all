package business

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"lui-for-all/backend/internal/contract"
)

// 角色常量。admin=管理员，user=普通用户，guest=访客。
const (
	RoleAdmin = "admin"
	RoleUser  = "user"
	RoleGuest = "guest"
)

// User 业务用户实体。
//   - Role：角色，决定管理权限边界（写入端点的 admin 校验由 router 中间件完成）。
//   - Status：active=启用、disabled=禁用；禁用用户不允许领活动、兑换与扣费。
//   - BillingScope：额度归属，sys_paid=消耗站长点数，self_paid=消耗自有 Key（仅统计）。
//   - 创建时同步建立对应计费范围的点数账户（额度归属），并补发所有生效中的
//     future_users 发放活动（与 Python grant_future_signup_credits 语义一致）。
type User struct {
	ID           string    `json:"id"`
	Username     string    `json:"username"`
	DisplayName  string    `json:"display_name"`
	Role         string    `json:"role"`
	Status       string    `json:"status"`
	BillingScope string    `json:"billing_scope"`
	Remark       string    `json:"remark"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// CreateUserRequest 创建用户请求。
type CreateUserRequest struct {
	Username       string `json:"username"`
	DisplayName    string `json:"display_name"`
	Role           string `json:"role"`
	BillingScope   string `json:"billing_scope"`
	Remark         string `json:"remark"`
	IdempotencyKey string `json:"idempotency_key"`
}

// UserCreated 是创建结果，附带本次自动发放的额度活动摘要。
type UserCreated struct {
	User    User           `json:"user"`
	Account AccountView    `json:"account"`
	Grants  []GrantOutcome `json:"grants"`
}

// CreateUser 创建用户：校验用户名唯一与角色合法，建立额度账户，补发未来注册活动。
func (s *Service) CreateUser(ctx context.Context, req CreateUserRequest) (UserCreated, error) {
	username := strings.TrimSpace(req.Username)
	if username == "" {
		return UserCreated{}, fmt.Errorf("username 不能为空")
	}
	role := req.Role
	if role == "" {
		role = RoleUser
	}
	switch role {
	case RoleAdmin, RoleUser, RoleGuest:
	default:
		return UserCreated{}, fmt.Errorf("非法角色 %q，仅支持 admin / user / guest", role)
	}
	scope := req.BillingScope
	if scope == "" {
		scope = ScopeSysPaid
	}
	if scope != ScopeSysPaid && scope != ScopeSelfPaid {
		return UserCreated{}, fmt.Errorf("非法额度归属 %q，仅支持 sys_paid / self_paid", scope)
	}
	key := idemKey("user_create", req.IdempotencyKey)
	return mutate(s, ctx, key, func(st *state) (UserCreated, error) {
		for _, u := range st.Users {
			if strings.EqualFold(u.Username, username) {
				return UserCreated{}, fmt.Errorf("用户名 %q 已存在", username)
			}
		}
		now := s.Now()
		u := &User{
			ID: contract.NewID(), Username: username, DisplayName: req.DisplayName,
			Role: role, Status: StatusActive, BillingScope: scope, Remark: req.Remark,
			CreatedAt: now, UpdatedAt: now,
		}
		if u.DisplayName == "" {
			u.DisplayName = username
		}
		st.Users[u.ID] = u

		// 额度归属：为用户的计费范围建立点数账户。
		acc := getOrCreateAccount(st, u.ID, scope, now)

		// 补发所有生效中的「未来注册自动发放」活动；每个活动对该用户只入账一次。
		grants := grantFutureSignupCampaigns(st, u.ID, scope, now)

		return UserCreated{
			User:    clone(*u),
			Account: accountView(acc),
			Grants:  grants,
		}, nil
	})
}

// GetUser 按 ID 读取用户。
func (s *Service) GetUser(ctx context.Context, id string) (User, error) {
	if id == "" {
		return User{}, fmt.Errorf("用户 ID 不能为空")
	}
	return view(s, ctx, func(st *state) (User, error) {
		u, ok := st.Users[id]
		if !ok {
			return User{}, fmt.Errorf("用户 %q 不存在", id)
		}
		return clone(*u), nil
	})
}

// FindUserByUsername 按登录名查找用户（供登录/归属校验使用）。
func (s *Service) FindUserByUsername(ctx context.Context, username string) (User, bool, error) {
	u, err := view(s, ctx, func(st *state) (User, error) {
		for _, u := range st.Users {
			if strings.EqualFold(u.Username, username) {
				return clone(*u), nil
			}
		}
		return User{}, fmt.Errorf("未找到")
	})
	if err != nil {
		return User{}, false, nil
	}
	return u, true, nil
}

// UserQuery 用户列表查询条件。
type UserQuery struct {
	Role   string `json:"role"`
	Status string `json:"status"`
	Limit  int    `json:"limit"`
	Offset int    `json:"offset"`
}

// ListUsers 列出用户，按创建时间倒序；支持角色/状态过滤与分页。
func (s *Service) ListUsers(ctx context.Context, q UserQuery) ([]User, error) {
	return view(s, ctx, func(st *state) ([]User, error) {
		rows := make([]*User, 0, len(st.Users))
		for _, u := range st.Users {
			if q.Role != "" && u.Role != q.Role {
				continue
			}
			if q.Status != "" && u.Status != q.Status {
				continue
			}
			rows = append(rows, u)
		}
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
				return rows[i].ID > rows[j].ID
			}
			return rows[i].CreatedAt.After(rows[j].CreatedAt)
		})
		if q.Offset > 0 {
			if q.Offset >= len(rows) {
				return []User{}, nil
			}
			rows = rows[q.Offset:]
		}
		limit := q.Limit
		if limit <= 0 {
			limit = 100
		}
		if limit > 500 {
			limit = 500
		}
		if len(rows) > limit {
			rows = rows[:limit]
		}
		out := make([]User, 0, len(rows))
		for _, u := range rows {
			out = append(out, clone(*u))
		}
		return out, nil
	})
}

// UpdateUserRequest 用户字段更新（零值表示不改）。
type UpdateUserRequest struct {
	DisplayName    *string `json:"display_name"`
	Role           *string `json:"role"`
	BillingScope   *string `json:"billing_scope"`
	Remark         *string `json:"remark"`
	IdempotencyKey string  `json:"idempotency_key"`
}

// UpdateUser 更新用户可编辑字段。角色/额度归属变更同步校验合法性。
func (s *Service) UpdateUser(ctx context.Context, id string, req UpdateUserRequest) (User, error) {
	if id == "" {
		return User{}, fmt.Errorf("用户 ID 不能为空")
	}
	if req.Role != nil {
		switch *req.Role {
		case RoleAdmin, RoleUser, RoleGuest:
		default:
			return User{}, fmt.Errorf("非法角色 %q", *req.Role)
		}
	}
	if req.BillingScope != nil && *req.BillingScope != ScopeSysPaid && *req.BillingScope != ScopeSelfPaid {
		return User{}, fmt.Errorf("非法额度归属 %q", *req.BillingScope)
	}
	key := idemKey("user_update", req.IdempotencyKey)
	return mutate(s, ctx, key, func(st *state) (User, error) {
		u, ok := st.Users[id]
		if !ok {
			return User{}, fmt.Errorf("用户 %q 不存在", id)
		}
		if req.DisplayName != nil {
			u.DisplayName = *req.DisplayName
		}
		if req.Role != nil {
			u.Role = *req.Role
		}
		if req.BillingScope != nil {
			u.BillingScope = *req.BillingScope
			// 额度归属变更后确保新范围的账户存在。
			getOrCreateAccount(st, u.ID, u.BillingScope, s.Now())
		}
		if req.Remark != nil {
			u.Remark = *req.Remark
		}
		u.UpdatedAt = s.Now()
		return clone(*u), nil
	})
}

// SetUserStatusRequest 启用 / 禁用用户。
type SetUserStatusRequest struct {
	Status         string `json:"status"`
	Operator       string `json:"operator"`
	Remark         string `json:"remark"`
	IdempotencyKey string `json:"idempotency_key"`
}

// SetUserStatus 切换用户启用状态。禁用时同步把其点数账户置为 disabled，
// 禁用/领活动/兑换/扣费入口会一并拒绝，保证「启用禁用」真正生效。
func (s *Service) SetUserStatus(ctx context.Context, id string, req SetUserStatusRequest) (User, error) {
	if id == "" {
		return User{}, fmt.Errorf("用户 ID 不能为空")
	}
	if req.Status != StatusActive && req.Status != StatusDisabled {
		return User{}, fmt.Errorf("非法用户状态 %q，仅支持 active / disabled", req.Status)
	}
	key := idemKey("user_status", req.IdempotencyKey)
	return mutate(s, ctx, key, func(st *state) (User, error) {
		u, ok := st.Users[id]
		if !ok {
			return User{}, fmt.Errorf("用户 %q 不存在", id)
		}
		now := s.Now()
		u.Status = req.Status
		u.UpdatedAt = now
		if a, ok := findAccount(st, u.ID, u.BillingScope); ok {
			if req.Status == StatusDisabled {
				a.Status = StatusDisabled
			} else {
				a.Status = StatusActive
			}
			a.UpdatedAt = now
		}
		return clone(*u), nil
	})
}

// DeleteUser 删除用户实体（账户与流水作为审计记录保留，并置为 disabled）。
func (s *Service) DeleteUser(ctx context.Context, id string, idem string) (OpResult, error) {
	if id == "" {
		return OpResult{}, fmt.Errorf("用户 ID 不能为空")
	}
	key := idemKey("user_delete", idem)
	return mutate(s, ctx, key, func(st *state) (OpResult, error) {
		u, ok := st.Users[id]
		if !ok {
			return OpResult{}, fmt.Errorf("用户 %q 不存在", id)
		}
		delete(st.Users, id)
		if a, ok := findAccount(st, u.ID, u.BillingScope); ok {
			a.Status = StatusDisabled
			a.UpdatedAt = s.Now()
		}
		return OpResult{OK: true, Message: "用户已删除，点数账户保留并禁用"}, nil
	})
}

// assertUserUsable 校验用户存在且启用；发放活动、兑换、扣费前统一调用。
func assertUserUsable(st *state, userID string) (*User, error) {
	u, ok := st.Users[userID]
	if !ok {
		return nil, fmt.Errorf("用户 %q 不存在", userID)
	}
	if u.Status != StatusActive {
		return nil, fmt.Errorf("用户 %q 当前为 %q 状态，不允许该操作", userID, u.Status)
	}
	return u, nil
}

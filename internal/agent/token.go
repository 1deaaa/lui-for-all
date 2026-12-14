package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"lui-for-all/backend/internal/jsonx"
)

// TokenManager 复刻原版的项目级令牌缓存：每项目一把锁、双重检查，
// 避免并发重复登录；401 时按项目失效。它只是性能优化，
// 跨进程正确性由目标系统自身的会话语义保证（AGENTS.md 2.4）。
type TokenManager struct {
	mu     sync.Mutex
	locks  map[string]*sync.Mutex
	tokens map[string]AuthToken
	client *http.Client
}

// NewTokenManager 构造令牌管理器。
func NewTokenManager(client *http.Client) *TokenManager {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &TokenManager{locks: map[string]*sync.Mutex{}, tokens: map[string]AuthToken{}, client: client}
}

// Invalidate 清除项目令牌缓存。
func (t *TokenManager) Invalidate(projectID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.tokens, projectID)
}

func (t *TokenManager) lockFor(projectID string) *sync.Mutex {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.locks[projectID] == nil {
		t.locks[projectID] = &sync.Mutex{}
	}
	return t.locks[projectID]
}

// Token 获取（必要时登录）项目令牌。终端用户自带 token 优先。
func (t *TokenManager) Token(ctx context.Context, projectID string, cred *Credentials, baseURL string) (AuthToken, error) {
	if cred == nil {
		return AuthToken{}, fmt.Errorf("未配置项目凭据")
	}
	if cred.UserTargetToken != "" {
		mode := "bearer"
		if cred.UserTargetCookieName != "" {
			mode = "cookie"
		}
		return AuthToken{Token: cred.UserTargetToken, Mode: mode, CookieName: cred.UserTargetCookieName}, nil
	}
	lock := t.lockFor(projectID)
	lock.Lock()
	defer lock.Unlock()
	t.mu.Lock()
	cached, ok := t.tokens[projectID]
	t.mu.Unlock()
	if ok {
		return cached, nil
	}
	token, err := t.login(ctx, cred, baseURL)
	if err != nil {
		return AuthToken{}, err
	}
	t.mu.Lock()
	t.tokens[projectID] = token
	t.mu.Unlock()
	return token, nil
}

var responseTokenKeys = []string{
	"access_token", "token", "jwt", "id_token", "session_token", "auth_token",
	"accessToken", "sessionToken", "api_key", "key", "Authorization", "authorization",
}

func (t *TokenManager) login(ctx context.Context, cred *Credentials, baseURL string) (AuthToken, error) {
	method, path := "POST", cred.LoginRouteID
	if strings.Contains(path, ":") {
		parts := strings.SplitN(path, ":", 2)
		method, path = strings.ToUpper(parts[0]), parts[1]
	}
	if path == "" || cred.Username == "" {
		return AuthToken{}, fmt.Errorf("项目登录配置不完整")
	}
	userField := cred.UsernameField
	if userField == "" {
		userField = "username"
	}
	passField := cred.PasswordField
	if passField == "" {
		passField = "password"
	}
	body, _ := jsonx.Marshal(map[string]any{userField: cred.Username, passField: cred.Password})
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(baseURL, "/")+path, strings.NewReader(string(body)))
	if err != nil {
		return AuthToken{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.client.Do(req)
	if err != nil {
		return AuthToken{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return AuthToken{}, fmt.Errorf("项目登录返回 %d", resp.StatusCode)
	}
	var decoded map[string]any
	_ = jsonx.UnmarshalLax(raw, &decoded)
	if token := findToken(decoded, 0); token != "" {
		return AuthToken{Token: token, Mode: "bearer"}, nil
	}
	for _, c := range resp.Cookies() {
		for _, key := range []string{"session", "sessionid", "token", "auth", "jwt", "connect.sid"} {
			if strings.Contains(strings.ToLower(c.Name), key) {
				return AuthToken{Token: c.Value, Mode: "cookie", CookieName: c.Name}, nil
			}
		}
	}
	return AuthToken{}, fmt.Errorf("登录响应中未找到 token 或会话 Cookie")
}

func findToken(m map[string]any, depth int) string {
	if depth > 2 || m == nil {
		return ""
	}
	for _, k := range responseTokenKeys {
		if v, ok := m[k].(string); ok && v != "" {
			return strings.TrimPrefix(v, "Bearer ")
		}
	}
	for _, v := range m {
		if nested, ok := v.(map[string]any); ok {
			if t := findToken(nested, depth+1); t != "" {
				return t
			}
		}
	}
	return ""
}

// AuthHeaders 生成 Bearer 模式的等价头集合（复刻原版 AuthSessionService.build_headers）。
func AuthHeaders(token AuthToken) (map[string]string, map[string]string) {
	if token.Token == "" {
		return map[string]string{}, map[string]string{}
	}
	if token.Mode == "cookie" {
		name := token.CookieName
		if name == "" {
			name = "session"
		}
		return map[string]string{}, map[string]string{name: token.Token}
	}
	return map[string]string{
		"Authorization":   "Bearer " + token.Token,
		"X-Session-Token": token.Token,
		"X-Auth-Token":    token.Token,
		"X-API-Key":       token.Token,
		"X-Token":         token.Token,
		"Token":           token.Token,
	}, map[string]string{}
}

// authHeaders 解析当前项目的认证头；无凭据时按匿名调用处理。
func (r *Runner) authHeaders(ctx context.Context, in Input) (map[string]string, map[string]string, error) {
	if in.Credentials == nil {
		return map[string]string{}, map[string]string{}, fmt.Errorf("未配置项目凭据，使用匿名调用")
	}
	if r.TokenManager == nil {
		return map[string]string{}, map[string]string{}, fmt.Errorf("令牌管理器未初始化")
	}
	token, err := r.TokenManager.Token(ctx, in.ProjectID, in.Credentials, in.Graph.RouteMap.BaseURL)
	if err != nil {
		return map[string]string{}, map[string]string{}, err
	}
	h, c := AuthHeaders(token)
	return h, c, nil
}

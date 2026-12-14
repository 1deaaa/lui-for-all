package app

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/config"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/store"
)

// AuthService 负责 JWT 双通道、密码文件与主体构造。
// 主体只能由服务端签发，前端或 LLM 传入的「已批准/角色」字段一律忽略。
type AuthService struct {
	Config *config.Config
	Store  *store.Facade
	Clock  clock.Clock
}

type jwtClaims struct {
	Subject       string `json:"sub"`
	Kind          string `json:"kind"`
	ProjectID     string `json:"project_id"`
	ProjectSlug   string `json:"project_slug"`
	SessionID     string `json:"session_id"`
	RoleID        string `json:"role_id"`
	RoleProfileID string `json:"role_profile_id"`
	Username      string `json:"username"`
	Scopes        string `json:"scopes"`
	DemoMode      bool   `json:"demo_mode,omitempty"`
	ExpiresAt     int64  `json:"exp"`
	IssuedAt      int64  `json:"iat"`
}

// IssueToken 签发 HS256 JWT，默认有效期 72 小时（与 Python 版一致）。
func (a *AuthService) IssueToken(subject, kind, projectID, sessionID, roleID, scopes string, ttl time.Duration) (string, error) {
	return a.issueTokenWithClaims(jwtClaims{
		Subject: subject, Kind: kind, ProjectID: projectID,
		SessionID: sessionID, RoleID: roleID, RoleProfileID: roleID, Scopes: scopes,
	}, ttl)
}

// IssueUserToken 签发终端用户 JWT，与 Python _create_user_jwt_token 逐字对齐：
// sub 恒为 "lui-user"，claims 含 project_id/project_slug/role_profile_id/username。
// 前端三处主体判定（payload.sub === 'lui-user'）依赖此形状，旧版 "lui-user:<name>"
// 写法会导致路由守卫与登录态判断全部失效。
func (a *AuthService) IssueUserToken(projectID, projectSlug, roleProfileID, username string, ttl time.Duration) (string, error) {
	return a.issueTokenWithClaims(jwtClaims{
		Subject: "lui-user", Kind: "user", ProjectID: projectID,
		ProjectSlug: projectSlug, RoleID: roleProfileID,
		RoleProfileID: roleProfileID, Username: username,
	}, ttl)
}

func (a *AuthService) issueTokenWithClaims(claims jwtClaims, ttl time.Duration) (string, error) {
	if a.Config == nil || a.Config.JWTSecret == "" {
		return "", fmt.Errorf("JWT 密钥未配置")
	}
	now := a.Clock.Now()
	if ttl <= 0 {
		ttl = 72 * time.Hour
	}
	claims.IssuedAt = now.Unix()
	claims.ExpiresAt = now.Add(ttl).Unix()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payloadBytes, err := contract.Marshal(claims)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	unsigned := header + "." + payload
	mac := hmac.New(sha256.New, []byte(a.Config.JWTSecret))
	_, _ = mac.Write([]byte(unsigned))
	signature := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return unsigned + "." + signature, nil
}

// VerifyToken 校验签名与有效期，并返回服务端认证主体。
func (a *AuthService) VerifyToken(token string) (contract.Principal, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return contract.Principal{}, fmt.Errorf("JWT 格式非法")
	}
	mac := hmac.New(sha256.New, []byte(a.Config.JWTSecret))
	_, _ = mac.Write([]byte(parts[0] + "." + parts[1]))
	expected := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(expected), []byte(parts[2])) {
		return contract.Principal{}, fmt.Errorf("JWT 签名不匹配")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return contract.Principal{}, err
	}
	var claims jwtClaims
	if err := contract.Unmarshal(raw, &claims); err != nil {
		return contract.Principal{}, err
	}
	if claims.ExpiresAt <= a.Clock.Now().Unix() {
		return contract.Principal{}, fmt.Errorf("JWT 已过期")
	}
	// 兼容旧版与 Python 双形状：Python admin sub=lui-admin 无 kind；
	// Python user sub=lui-user 无 kind。Go 内部签发恒带 kind。
	// 以 sub 为准判定主体，kind 缺失时由 sub 推导，禁止仅因缺 kind 拒绝旧 token。
	if claims.Subject == "" {
		return contract.Principal{}, fmt.Errorf("JWT 主体非法")
	}
	if claims.Kind != "admin" && claims.Kind != "user" {
		switch claims.Subject {
		case "lui-admin":
			claims.Kind = "admin"
		case "lui-user":
			claims.Kind = "user"
		default:
			// 旧 Go 版错误形状 sub=lui-user:<name>：用户名段即 username。
			if strings.HasPrefix(claims.Subject, "lui-user:") {
				claims.Kind = "user"
				if claims.Username == "" {
					claims.Username = strings.TrimPrefix(claims.Subject, "lui-user:")
				}
			} else {
				return contract.Principal{}, fmt.Errorf("JWT 主体非法")
			}
		}
	}
	// 对齐 Python verify_jwt_token：演示 token 在演示模式关闭后立即失效。
	if claims.DemoMode && !a.Config.Runtime().DemoMode {
		return contract.Principal{}, fmt.Errorf("演示模式已关闭，演示令牌失效")
	}
	roleID := claims.RoleID
	if roleID == "" {
		roleID = claims.RoleProfileID
	}
	if claims.RoleProfileID == "" {
		claims.RoleProfileID = roleID
	}
	principal := contract.Principal{
		Subject: claims.Subject, Kind: claims.Kind,
		ProjectID: claims.ProjectID, ProjectSlug: claims.ProjectSlug,
		SessionID: claims.SessionID,
		RoleID:    roleID, RoleProfileID: claims.RoleProfileID,
		Username: claims.Username,
	}
	if claims.Scopes != "" {
		principal.Scopes = strings.Split(claims.Scopes, ",")
	}
	return principal, nil
}

// PasswordHash 复刻 Python 版 password.txt 的哈希算法。
func (a *AuthService) PasswordHash(password, salt string) string {
	sum := sha256.Sum256([]byte(salt + ":" + password))
	return hex.EncodeToString(sum[:])
}

// ValidatePasswordStrength 复刻 Python _validate_password_strength。
// 返回错误信息，通过则返回空字符串。
func ValidatePasswordStrength(password string) string {
	if len(password) < 8 {
		return "密码长度不能少于8位"
	}
	hasUpper, hasLower, hasDigit := false, false, false
	for _, r := range password {
		switch {
		case r >= 'A' && r <= 'Z':
			hasUpper = true
		case r >= 'a' && r <= 'z':
			hasLower = true
		case r >= '0' && r <= '9':
			hasDigit = true
		}
	}
	if !hasUpper {
		return "密码必须包含至少一个大写字母"
	}
	if !hasLower {
		return "密码必须包含至少一个小写字母"
	}
	if !hasDigit {
		return "密码必须包含至少一个数字"
	}
	return ""
}

// ErrPasswordAlreadySet 表示密码文件已存在，拒绝重复设置（对齐 Python 409）。
var ErrPasswordAlreadySet = fmt.Errorf("密码已设置，无法重复设置")

// ErrWeakPassword 表示密码强度不足（对齐 Python 422）。
var ErrWeakPassword = fmt.Errorf("密码强度不足")

// SetupPassword 写入 workspace/password.txt。
// 已设置时直接拒绝且不覆盖（安全回归修复）；写入走临时文件+原子替换，
// 与 Python _save_password_hash 的 os.replace 语义一致，失败不半写。
func (a *AuthService) SetupPassword(password string) error {
	path := filepath.Join(a.Config.WorkspaceDir, "password.txt")
	if info, err := os.Stat(path); err == nil && info.Size() > 0 {
		return ErrPasswordAlreadySet
	}
	if msg := ValidatePasswordStrength(password); msg != "" {
		return fmt.Errorf("%w: %s", ErrWeakPassword, msg)
	}
	saltBytes := make([]byte, 16)
	if _, err := rand.Read(saltBytes); err != nil {
		return err
	}
	salt := hex.EncodeToString(saltBytes)
	record := struct {
		Salt string `json:"salt"`
		Hash string `json:"hash"`
	}{salt, a.PasswordHash(password, salt)}
	raw, err := contract.Marshal(record)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".password.txt.*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// ErrPasswordNotSet 表示尚未设置管理密码（对齐 Python login 400）。
var ErrPasswordNotSet = fmt.Errorf("尚未设置管理密码，请先设置密码")

// ErrPasswordWrong 表示密码错误（对齐 Python login 401）。
var ErrPasswordWrong = fmt.Errorf("密码错误")

// PasswordSet 判断密码文件是否已设置（非空即视为已设置，与 Python _is_password_set 一致）。
func (a *AuthService) PasswordSet() bool {
	path := filepath.Join(a.Config.WorkspaceDir, "password.txt")
	info, err := os.Stat(path)
	return err == nil && info.Size() > 0
}

// Login 校验管理端密码并签发 admin token。
func (a *AuthService) Login(password string) (string, error) {
	path := filepath.Join(a.Config.WorkspaceDir, "password.txt")
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", ErrPasswordNotSet
	}
	var record struct {
		Salt string `json:"salt"`
		Hash string `json:"hash"`
	}
	if err := contract.Unmarshal(raw, &record); err != nil {
		return "", err
	}
	if !hmac.Equal([]byte(record.Hash), []byte(a.PasswordHash(password, record.Salt))) {
		return "", ErrPasswordWrong
	}
	return a.IssueToken("lui-admin", "admin", "", "", "", "*", 72*time.Hour)
}

// IssueDemoToken 签发演示模式 admin token（demo_mode=true）。
// 对齐 Python _create_jwt_token(demo_mode=True)：演示关闭后 VerifyToken 直接失效。
func (a *AuthService) IssueDemoToken() (string, error) {
	if a.Config == nil || a.Config.JWTSecret == "" {
		return "", fmt.Errorf("JWT 密钥未配置")
	}
	now := a.Clock.Now()
	ttl := 72 * time.Hour
	claims := jwtClaims{
		Subject: "lui-admin", Kind: "admin", Scopes: "*",
		DemoMode:  true,
		IssuedAt:  now.Unix(),
		ExpiresAt: now.Add(ttl).Unix(),
	}
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payloadBytes, err := contract.Marshal(claims)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	unsigned := header + "." + payload
	mac := hmac.New(sha256.New, []byte(a.Config.JWTSecret))
	_, _ = mac.Write([]byte(unsigned))
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

// Status 返回认证状态，供 /api/auth/status 使用。
func (a *AuthService) Status() map[string]any {
	path := filepath.Join(a.Config.WorkspaceDir, "password.txt")
	_, err := os.Stat(path)
	set := err == nil
	return map[string]any{
		// password_set 是对外契约字段（API_REFERENCE §1.3.1），前端据此决定是否
		// 触发演示模式自动登录；initialized 是 Go 版早期别名，保留以兼容既有调用方。
		"password_set": set,
		"initialized":  set,
		"demo_mode":    a.Config.Runtime().DemoMode,
	}
}

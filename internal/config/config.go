// Package config 负责读取环境变量与 workspace/.env，并保持与 Python 版完全一致的键名与优先级。
package config

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// Config 与 Python 版 app/config.py 的 LUI_* / LLM_KEY / AGENT_MATCHBOX_HOME 一一对应。
type Config struct {
	AppName              string
	Debug                bool
	DBPath               string
	CheckpointDBPath     string
	JWTSecret            string
	MCPAPIToken          string
	SafetyDefaultAction  string
	DemoMode             bool
	OTLPEndpoint         string
	SampleFastAPIBaseURL string
	SampleNodeBaseURL    string
	LLMKey               string
	MatchboxHome         string
	Port                 string
	WorkspaceDir         string
	FrontendDistDir      string
	BackendForTestDir    string

	// runtime 保存 /api/settings 修改后的运行时设置。
	// 导出字段保留为"启动时的 .env 快照"：测试与命令行工具仍可用字面量构造 Config，
	// 而运行中的读写统一走 Runtime/ApplyRuntime，避免 settingsPut 与请求处理产生数据竞争。
	runtime atomic.Pointer[RuntimeSettings]
}

// RuntimeSettings 是三个可由管理台即时修改的全局设置（API_REFERENCE §6.3）。
// 与 Python 版 save_runtime_settings 的 os.environ + reload_settings() 等价：
// 改完立刻对后续请求生效，同时写回 .env 保证重启后仍生效。
type RuntimeSettings struct {
	MCPAPIToken         string
	SafetyDefaultAction string
	DemoMode            bool
}

// Runtime 返回当前生效的设置。未发生运行时修改时回落到启动快照。
func (c *Config) Runtime() RuntimeSettings {
	if p := c.runtime.Load(); p != nil {
		return *p
	}
	return RuntimeSettings{
		MCPAPIToken:         c.MCPAPIToken,
		SafetyDefaultAction: c.SafetyDefaultAction,
		DemoMode:            c.DemoMode,
	}
}

// ApplyRuntime 原子替换运行时设置。
func (c *Config) ApplyRuntime(s RuntimeSettings) {
	if s.SafetyDefaultAction == "" {
		s.SafetyDefaultAction = "confirm"
	}
	c.runtime.Store(&s)
}

var envMu sync.Mutex

// Load 读取 .env 与进程环境，环境变量优先。
// LUI_JWT_SECRET 缺省时生成随机密钥并写回 workspace/.env（与 Python 版行为一致）。
func Load(workspaceDir string) (*Config, error) {
	if workspaceDir == "" {
		workspaceDir = "workspace"
	}
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建 workspace 失败: %w", err)
	}
	fileValues, err := readEnvFile(filepath.Join(workspaceDir, ".env"))
	if err != nil {
		return nil, err
	}
	get := func(key string) string {
		// 显式非空的环境变量优先；空值视为未设置，回退到 .env。
		if v, ok := os.LookupEnv(key); ok && v != "" {
			return v
		}
		return fileValues[key]
	}
	c := &Config{
		AppName:              firstNonEmpty(get("LUI_APP_NAME"), "LUI-for-All"),
		Debug:                parseBool(get("LUI_DEBUG"), false),
		DBPath:               firstNonEmpty(get("LUI_DB_PATH"), filepath.Join(workspaceDir, "lui.db")),
		CheckpointDBPath:     firstNonEmpty(get("LUI_CHECKPOINT_DB_PATH"), filepath.Join(workspaceDir, "checkpoints.db")),
		JWTSecret:            get("LUI_JWT_SECRET"),
		MCPAPIToken:          get("LUI_MCP_API_TOKEN"),
		SafetyDefaultAction:  firstNonEmpty(get("LUI_SAFETY_DEFAULT_ACTION"), "confirm"),
		DemoMode:             parseBool(get("LUI_DEMO_MODE"), false),
		OTLPEndpoint:         get("LUI_OTLP_ENDPOINT"),
		SampleFastAPIBaseURL: firstNonEmpty(get("LUI_SAMPLE_FASTAPI_BASE_URL"), "http://sample-fastapi:8010"),
		SampleNodeBaseURL:    firstNonEmpty(get("LUI_SAMPLE_NODE_BASE_URL"), "http://sample-node:8020"),
		LLMKey:               get("LLM_KEY"),
		MatchboxHome:         firstNonEmpty(get("AGENT_MATCHBOX_HOME"), filepath.Join(workspaceDir, "agent_matchbox")),
		Port:                 firstNonEmpty(get("PORT"), "6689"),
		WorkspaceDir:         workspaceDir,
		FrontendDistDir:      firstNonEmpty(get("LUI_FRONTEND_DIST"), "frontend_dist"),
		BackendForTestDir:    firstNonEmpty(get("LUI_BACKEND_FOR_TEST"), "backend_for_test"),
	}
	if c.JWTSecret == "" {
		secret, err := randomSecret()
		if err != nil {
			return nil, err
		}
		c.JWTSecret = secret
		if err := SetEnvFileKey(filepath.Join(workspaceDir, ".env"), "LUI_JWT_SECRET", secret); err != nil {
			return nil, err
		}
	}
	if c.CheckpointDBPath == "" {
		return nil, fmt.Errorf("checkpoint 路径不能为空")
	}
	return c, nil
}

// Addr 返回监听地址。
func (c *Config) Addr() string {
	return ":" + c.Port
}

func randomSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("生成 JWT 密钥失败: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func parseBool(s string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func readEnvFile(path string) (map[string]string, error) {
	out := map[string]string{}
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return nil, fmt.Errorf("读取 .env 失败: %w", err)
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), "\"'")
		if k != "" {
			out[k] = v
		}
	}
	return out, nil
}

// SetEnvFileKey 原子更新 .env 中的单个键，供设置端点热加载使用。
func SetEnvFileKey(path, key, value string) error {
	return SetEnvFileKeys(path, map[string]string{key: value})
}

// SetEnvFileKeys 一次性原子更新多个键。分多次调用 SetEnvFileKey 在并发请求下
// 会互相覆盖（每次"读-改-写"只锁住单步），/api/settings 正好要同时写三个键。
func SetEnvFileKeys(path string, patch map[string]string) error {
	envMu.Lock()
	defer envMu.Unlock()
	values, err := readEnvFile(path)
	if err != nil {
		return err
	}
	maps.Copy(values, patch)
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&sb, "%s=%s\n", k, values[k])
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(sb.String()), 0o600); err != nil {
		return fmt.Errorf("写入 .env 临时文件失败: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("替换 .env 失败: %w", err)
	}
	return nil
}

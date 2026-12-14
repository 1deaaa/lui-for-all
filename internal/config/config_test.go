package config_test

import (
	"os"
	"strings"
	"testing"

	"lui-for-all/backend/internal/config"
)

func TestLoadGeneratesAndPersistsJWTSecret(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LUI_JWT_SECRET", "")
	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JWTSecret == "" {
		t.Fatal("未生成 JWT 密钥")
	}
	raw, err := os.ReadFile(dir + "/.env")
	if err != nil {
		t.Fatalf("未写回 .env: %v", err)
	}
	if !strings.Contains(string(raw), "LUI_JWT_SECRET="+cfg.JWTSecret) {
		t.Fatalf(".env 未持久化密钥: %s", raw)
	}
	again, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if again.JWTSecret != cfg.JWTSecret {
		t.Fatal("重启后 JWT 密钥应稳定")
	}
	if cfg.Port != "6689" || cfg.Addr() != ":6689" {
		t.Fatalf("默认端口错误: %s", cfg.Addr())
	}
}

func TestSetEnvFileKeyKeepsOtherKeys(t *testing.T) {
	path := t.TempDir() + "/.env"
	if err := os.WriteFile(path, []byte("A=1\nB=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.SetEnvFileKey(path, "A", "changed"); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), "A=changed") || !strings.Contains(string(raw), "B=2") {
		t.Fatalf("更新 .env 丢失其它键: %s", raw)
	}
}

func TestEnvironmentOverridesEnvFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LUI_APP_NAME", "from-env")
	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AppName != "from-env" {
		t.Fatalf("环境变量未覆盖 .env: %s", cfg.AppName)
	}
	if cfg.SafetyDefaultAction != "confirm" {
		t.Fatalf("默认安全动作应为 confirm，实际 %s", cfg.SafetyDefaultAction)
	}
}

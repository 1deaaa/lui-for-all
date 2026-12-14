package llm

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

var envPlaceholder = regexp.MustCompile(`^\{\s*([A-Za-z_][A-Za-z0-9_]*)\s*\}$`)

// SecretStatus 与 Python 版 SecretResolution.status 一致。
type SecretStatus string

const (
	SecretEmpty      SecretStatus = "empty"
	SecretPlain      SecretStatus = "plain"
	SecretSuccess    SecretStatus = "success"
	SecretMissingKey SecretStatus = "missing_key"
	SecretFailed     SecretStatus = "failed"
	SecretEnvRef     SecretStatus = "env_ref"
)

// SecretResolution 是密钥解析结果，携带状态而不是抛异常，便于 GUI 展示。
type SecretResolution struct {
	Status SecretStatus `json:"status"`
	Value  string       `json:"value,omitempty"`
	Detail string       `json:"detail,omitempty"`
}

// ResolveSecret 解析三种形态：{ENV_VAR} 占位符 / ENC: 或 GCM: 密文 / 明文。
// 支持 Python 版最多 5 层嵌套 ENC: 解包。
func (v *KeyVault) ResolveSecret(value string) SecretResolution {
	s := strings.TrimSpace(value)
	if s == "" {
		return SecretResolution{Status: SecretEmpty}
	}
	if m := envPlaceholder.FindStringSubmatch(s); m != nil {
		if env, ok := os.LookupEnv(m[1]); ok && env != "" {
			return SecretResolution{Status: SecretEnvRef, Value: env, Detail: m[1]}
		}
		return SecretResolution{Status: SecretMissingKey, Detail: "环境变量 " + m[1] + " 未设置"}
	}
	if !strings.HasPrefix(s, "ENC:") && !strings.HasPrefix(s, "GCM:") {
		return SecretResolution{Status: SecretPlain, Value: s}
	}
	cur := s
	for range 5 {
		plain, err := v.Decrypt(cur)
		if err != nil {
			return SecretResolution{Status: SecretFailed, Detail: err.Error()}
		}
		if !strings.HasPrefix(plain, "ENC:") && !strings.HasPrefix(plain, "GCM:") {
			return SecretResolution{Status: SecretSuccess, Value: plain}
		}
		cur = plain
	}
	return SecretResolution{Status: SecretFailed, Detail: "嵌套密文层数超过 5"}
}

// EncryptLegacy 生成 Python 版可解开的 "ENC:" Fernet token。
// 导出 matchbox_key.yaml 时使用，保证与既有 Python 工具链双向兼容。
func (v *KeyVault) EncryptLegacy(plaintext string) (string, error) {
	block, err := aes.NewCipher(v.key[16:])
	if err != nil {
		return "", err
	}
	iv := make([]byte, aes.BlockSize)
	if _, err := rand.Read(iv); err != nil {
		return "", err
	}
	pad := aes.BlockSize - len(plaintext)%aes.BlockSize
	plain := make([]byte, len(plaintext)+pad)
	copy(plain, plaintext)
	for i := len(plaintext); i < len(plain); i++ {
		plain[i] = byte(pad)
	}
	ciphertext := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, plain)

	raw := make([]byte, 0, 1+8+16+len(ciphertext)+32)
	raw = append(raw, 0x80)
	var ts [8]byte
	binary.BigEndian.PutUint64(ts[:], uint64(time.Now().Unix()))
	raw = append(raw, ts[:]...)
	raw = append(raw, iv...)
	raw = append(raw, ciphertext...)
	h := hmac.New(sha256.New, v.key[:16])
	_, _ = h.Write(raw)
	raw = append(raw, h.Sum(nil)...)
	return "ENC:" + base64.URLEncoding.EncodeToString(raw), nil
}

// IsEncrypted 判断值是否为受支持的密文格式。
func IsEncrypted(value string) bool {
	return strings.HasPrefix(value, "ENC:") || strings.HasPrefix(value, "GCM:")
}

// HasActiveKey 报告当前进程是否具备可用主密钥。
func (v *KeyVault) HasActiveKey() bool { return v != nil && v.key != [32]byte{} }

// MasterKeyHint 返回主密钥指纹前 4 位，绝不暴露明文。
func (v *KeyVault) MasterKeyHint() string {
	if v == nil {
		return ""
	}
	sum := sha256.Sum256(v.key[:])
	return fmt.Sprintf("%x", sum[:2])
}

// decodeFernetBase64 同时兼容 Python urlsafe_b64encode（带 = padding）与
// Go RawURLEncoding（无 padding）；原实现只支持后者，无法读取真实 Python 密文。
func decodeFernetBase64(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if raw, err := base64.URLEncoding.DecodeString(s); err == nil {
		return raw, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
	if err != nil {
		return nil, errors.New("解码 Fernet 令牌失败")
	}
	return raw, nil
}

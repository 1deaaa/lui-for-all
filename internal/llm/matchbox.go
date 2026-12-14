package llm

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"lui-for-all/backend/internal/contract"
)

// ErrQuotaExceeded 表示额度/配额预检失败。
var ErrQuotaExceeded = errors.New("llm: 额度或配额不足")

// UsageEntry 是一次模型调用的用量结算记录（不含提示词正文）。
type UsageEntry struct {
	UserID           string    `json:"user_id"`
	Model            string    `json:"model"`
	PromptTokens     int       `json:"prompt_tokens"`
	CompletionTokens int       `json:"completion_tokens"`
	Cost             float64   `json:"cost"`
	CreatedAt        time.Time `json:"created_at"`
}

// CreditLedger 是运行时的额度预检与结算子集，运营后台逻辑不进入执行链路。
type CreditLedger struct {
	mu       sync.Mutex
	balances map[string]float64
	entries  []UsageEntry
}

// NewCreditLedger 构造额度账本。
func NewCreditLedger() *CreditLedger {
	return &CreditLedger{balances: map[string]float64{}}
}

// Grant 增加用户额度。
func (l *CreditLedger) Grant(userID string, amount float64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.balances[userID] += amount
}

// Precheck 在调用前检查额度。
func (l *CreditLedger) Precheck(userID string, estimate float64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.balances[userID] < estimate {
		return fmt.Errorf("%w: user=%s estimate=%.4f", ErrQuotaExceeded, userID, estimate)
	}
	return nil
}

// Settle 在调用后按 token 用量结算。
func (l *CreditLedger) Settle(userID string, c Completion) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	cost := float64(c.PromptTokens+c.CompletionTokens) * 0.000002
	l.balances[userID] -= cost
	l.entries = append(l.entries, UsageEntry{
		UserID: userID, Model: c.Model,
		PromptTokens: c.PromptTokens, CompletionTokens: c.CompletionTokens,
		Cost: cost, CreatedAt: time.Now().UTC(),
	})
	return nil
}

// Entries 返回用量记录副本。
func (l *CreditLedger) Entries() []UsageEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]UsageEntry, len(l.entries))
	copy(out, l.entries)
	return out
}

// KeyVault 管理 LLM API Key：新格式 AES-GCM，兼容读取 Python 版 Fernet 密文。
type KeyVault struct {
	key [32]byte
}

// NewKeyVault 由 LLM_KEY 派生 32 字节主密钥（与 Python 版 Fernet 派生方式等价）。
func NewKeyVault(masterKey string) *KeyVault {
	v := &KeyVault{}
	v.key = sha256.Sum256([]byte(masterKey))
	return v
}

// Encrypt 生成 "GCM:" 前缀的新格式密文。
func (v *KeyVault) Encrypt(plaintext string) (string, error) {
	block, err := aes.NewCipher(v.key[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return "GCM:" + base64.RawURLEncoding.EncodeToString(sealed), nil
}

// Decrypt 兼容三种格式：新 AES-GCM、旧 Fernet（ENC:）、以及明文过渡值。
func (v *KeyVault) Decrypt(value string) (string, error) {
	switch {
	case strings.HasPrefix(value, "GCM:"):
		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(value, "GCM:"))
		if err != nil {
			return "", err
		}
		block, err := aes.NewCipher(v.key[:])
		if err != nil {
			return "", err
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			return "", err
		}
		if len(raw) < gcm.NonceSize() {
			return "", fmt.Errorf("密文过短")
		}
		plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
		if err != nil {
			return "", fmt.Errorf("解密失败: %w", err)
		}
		return string(plain), nil
	case strings.HasPrefix(value, "ENC:"):
		return decryptFernet(strings.TrimPrefix(value, "ENC:"), v.key[:])
	default:
		return value, nil
	}
}

// decryptFernet 只读解密 Python cryptography.fernet 生成的 token。
// 布局：0x80 | 8B 时间戳 | 16B IV | AES-128-CBC(PKCS7) 密文 | 32B HMAC-SHA256。
func decryptFernet(token string, key []byte) (string, error) {
	raw, err := decodeFernetBase64(token)
	if err != nil {
		return "", err
	}
	const headerLen = 1 + 8 + 16
	const macLen = 32
	if len(raw) < headerLen+16+macLen || raw[0] != 0x80 {
		return "", fmt.Errorf("解码 Fernet 令牌失败：结构非法")
	}
	body := raw[:len(raw)-macLen]
	mac := raw[len(raw)-macLen:]
	h := hmac.New(sha256.New, key[:16])
	_, _ = h.Write(body)
	if !hmac.Equal(h.Sum(nil), mac) {
		return "", fmt.Errorf("解码 Fernet 令牌失败：签名不匹配")
	}
	iv := raw[9 : 9+16]
	ciphertext := raw[headerLen : len(raw)-macLen]
	if len(ciphertext)%aes.BlockSize != 0 {
		return "", fmt.Errorf("解密 Fernet 令牌失败：密文长度非法")
	}
	block, err := aes.NewCipher(key[16:])
	if err != nil {
		return "", err
	}
	mode := cipher.NewCBCDecrypter(block, iv)
	plain := make([]byte, len(ciphertext))
	mode.CryptBlocks(plain, ciphertext)
	if len(plain) == 0 {
		return "", fmt.Errorf("解密 Fernet 令牌失败：明文为空")
	}
	pad := int(plain[len(plain)-1])
	if pad < 1 || pad > aes.BlockSize || pad > len(plain) {
		return "", fmt.Errorf("解密 Fernet 令牌失败：PKCS7 填充非法")
	}
	for _, b := range plain[len(plain)-pad:] {
		if int(b) != pad {
			return "", fmt.Errorf("解密 Fernet 令牌失败：PKCS7 填充非法")
		}
	}
	return string(plain[:len(plain)-pad]), nil
}

func decodeJSON(r io.Reader, out any) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	return contract.Unmarshal(b, out)
}

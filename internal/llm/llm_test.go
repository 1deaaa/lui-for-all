package llm

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestFakeProviderCompleteAndStructured(t *testing.T) {
	p := &FakeProvider{Reply: "```json\n{\"action\":\"buy\",\"value\":2}\n```"}
	var out struct {
		Action string `json:"action"`
		Value  int    `json:"value"`
	}
	if err := p.Structured(context.Background(), "prompt", &out); err != nil {
		t.Fatal(err)
	}
	if out.Action != "buy" || out.Value != 2 || p.Calls != 1 {
		t.Fatalf("结构化输出解析错误: %+v calls=%d", out, p.Calls)
	}
	p.Err = errors.New("upstream down")
	if _, err := p.Complete(context.Background(), "x"); err == nil {
		t.Fatal("上游错误必须透传")
	}
}

func TestOpenAICompatibleProvider(t *testing.T) {
	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"候选文本"}}],"usage":{"prompt_tokens":3,"completion_tokens":4}}`))
	}))
	defer srv.Close()
	p := NewOpenAICompatibleProvider(srv.URL, "sk-test", "model-x")
	content, err := p.Complete(context.Background(), "你好")
	if err != nil {
		t.Fatal(err)
	}
	if content != "候选文本" || gotPath != "/chat/completions" || gotAuth != "Bearer sk-test" {
		t.Fatalf("上游调用异常: content=%s path=%s auth=%s", content, gotPath, gotAuth)
	}
}

func TestKeyVaultAESGCMRoundTripAndPlaintextFallback(t *testing.T) {
	v := NewKeyVault("LLM_KEY")
	encrypted, err := v.Encrypt("sk-secret")
	if err != nil {
		t.Fatal(err)
	}
	if len(encrypted) < 5 || encrypted[:4] != "GCM:" {
		t.Fatalf("密文格式错误: %s", encrypted)
	}
	plain, err := v.Decrypt(encrypted)
	if err != nil || plain != "sk-secret" {
		t.Fatalf("解密失败: %s %v", plain, err)
	}
	if again, _ := v.Encrypt("sk-secret"); again == encrypted {
		t.Fatal("相同明文两次加密必须不同（随机 nonce）")
	}
	if plain, err := v.Decrypt("plain-key"); err != nil || plain != "plain-key" {
		t.Fatal("明文过渡值应原样返回")
	}
	if _, err := v.Decrypt("GCM:not-base64!!"); err == nil {
		t.Fatal("非法密文必须报错")
	}
	// 篡改 nonce 区域的中间字符，确保 GCM 认证必然失败（改尾部 base64 字符可能只影响填充位）。
	mutated := []byte(encrypted)
	const noncePos = 8
	if mutated[noncePos] == 'Q' {
		mutated[noncePos] = 'R'
	} else {
		mutated[noncePos] = 'Q'
	}
	if _, err := v.Decrypt(string(mutated)); err == nil {
		t.Fatal("被篡改的密文必须报错")
	}
}

// fernetTokenForTest 按 Python cryptography.fernet 规范构造 token，验证只读兼容实现。
func fernetTokenForTest(t *testing.T, key []byte, plaintext string) string {
	t.Helper()
	timestamp := make([]byte, 8)
	binary.BigEndian.PutUint64(timestamp, uint64(time.Now().Unix()))
	iv := make([]byte, aes.BlockSize)
	if _, err := rand.Read(iv); err != nil {
		t.Fatal(err)
	}
	padding := aes.BlockSize - len(plaintext)%aes.BlockSize
	padded := append([]byte(plaintext), bytes.Repeat([]byte{byte(padding)}, padding)...)
	block, err := aes.NewCipher(key[16:])
	if err != nil {
		t.Fatal(err)
	}
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, padded)
	body := []byte{0x80}
	body = append(body, timestamp...)
	body = append(body, iv...)
	body = append(body, ciphertext...)
	mac := hmac.New(sha256.New, key[:16])
	_, _ = mac.Write(body)
	body = append(body, mac.Sum(nil)...)
	return base64.RawURLEncoding.EncodeToString(body)
}

func TestKeyVaultDecryptsLegacyFernet(t *testing.T) {
	v := NewKeyVault("LLM_KEY")
	token := fernetTokenForTest(t, v.key[:], "ENC 旧密钥 sk-legacy")
	plain, err := v.Decrypt("ENC:" + token)
	if err != nil || plain != "ENC 旧密钥 sk-legacy" {
		t.Fatalf("Fernet 兼容解密失败: %q %v", plain, err)
	}
	if _, err := decryptFernet(token+"tampered", v.key[:]); err == nil {
		t.Fatal("签名不匹配的 Fernet token 必须被拒绝")
	}
	if _, err := decryptFernet("AAAA", v.key[:]); err == nil {
		t.Fatal("结构非法的 Fernet token 必须被拒绝")
	}
}

func TestCreditLedgerPrecheckAndSettle(t *testing.T) {
	ledger := NewCreditLedger()
	if err := ledger.Precheck("user-1", 0.001); err == nil {
		t.Fatal("零余额必须通过预检拒绝")
	}
	ledger.Grant("user-1", 1)
	if err := ledger.Precheck("user-1", 0.001); err != nil {
		t.Fatalf("有余额时预检失败: %v", err)
	}
	if err := ledger.Settle("user-1", Completion{
		Model: "m", PromptTokens: 100, CompletionTokens: 50,
	}); err != nil {
		t.Fatal(err)
	}
	entries := ledger.Entries()
	if len(entries) != 1 || entries[0].Cost <= 0 {
		t.Fatalf("用量结算记录错误: %+v", entries)
	}
}

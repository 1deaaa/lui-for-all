package contract_test

// 本文件是「代码必须全局符合 Go 1.27 语法、且真正吃到 1.24~1.27 新能力」的编译期与运行期验收。
// 任何一个新语法被降级或误用，go test 会直接编译失败。

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"net/url"
	"runtime/pprof"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"lui-for-all/backend/internal/contract"
)

// 1.24 泛型类型别名。
type Pair[K comparable, V any] = struct {
	Key   K
	Value V
}

// 1.26 泛型类型可在约束中自引用。
type Adder[A Adder[A]] interface{ Add(A) A }

type amount int

func (a amount) Add(b amount) amount { return a + b }

func addAll[A Adder[A]](x, y A) A { return x.Add(y) }

// 1.27 泛型方法：具体类型可声明自己的类型参数（接口方法不允许）。
type box[T any] struct{ value T }

func (b box[T]) Map[U any](fn func(T) U) box[U] { return box[U]{value: fn(b.value)} }

// 1.27 函数类型推断泛化到「赋值给函数类型变量 / 转换为函数类型」。
func identity[T any](v T) T { return v }

func TestGo127LanguageFeatures(t *testing.T) {
	pair := Pair[string, int]{Key: "a", Value: 1}
	if pair.Key != "a" || pair.Value != 1 {
		t.Fatal("泛型类型别名失败")
	}
	if got := addAll(amount(2), amount(3)); got != amount(5) {
		t.Fatal("自引用泛型约束失败")
	}
	b := box[int]{value: 21}.Map(func(v int) string { return fmt.Sprint(v * 2) })
	if b.value != "42" {
		t.Fatalf("泛型方法失败: %+v", b)
	}
	// 1.27 允许把泛型函数显式转换为匹配的函数类型（推断出 T=int）。
	typed := (func(int) int)(identity) //nolint:unconvert // 显式转换正是 Go 1.27 函数类型推断的验收点
	if typed(7) != 7 {
		t.Fatal("函数类型推断失败")
	}
	// 1.26 new(expr) 直接由表达式构造指针。
	age := 27
	person := struct {
		Age *int `json:"age"`
	}{Age: new(age * 2)}
	if person.Age == nil || *person.Age != 54 {
		t.Fatal("new(expr) 失败")
	}
	// 1.27 标准库 uuid（UUIDv7 时间有序）
	id1, id2 := contract.NewID(), contract.NewID()
	if id1 == id2 || len(id1) != 36 {
		t.Fatalf("UUIDv7 失败: %s %s", id1, id2)
	}
	if _, err := uuid.Parse(id1); err != nil {
		t.Fatalf("uuid.Parse 失败: %v", err)
	}
	// 1.27 strings.CutLast
	before, after, found := strings.CutLast("a/b/c", "/")
	if !found || before != "a/b" || after != "c" {
		t.Fatal("CutLast 失败")
	}
	// 1.27 URL.Clone 深拷贝
	original, _ := url.Parse("https://example.com/v1?a=1")
	clone := original.Clone()
	q := clone.Query()
	q.Set("a", "2")
	clone.RawQuery = q.Encode()
	if !strings.Contains(clone.String(), "a=2") || !strings.Contains(original.String(), "a=1") {
		t.Fatal("URL.Clone 不是深拷贝")
	}
	// 1.26 errors.AsType
	wrapped := fmt.Errorf("outer: %w", &contract.Failure{Kind: contract.FailureTransport})
	typedErr, ok := errors.AsType[*contract.Failure](wrapped)
	if !ok || typedErr.Kind != contract.FailureTransport {
		t.Fatal("errors.AsType 失败")
	}
	// 1.27 hash/maphash.Hasher 协议
	var hasher maphash.Hasher[string] = maphash.ComparableHasher[string]{}
	seed := maphash.MakeSeed()
	var h1, h2 maphash.Hash
	h1.SetSeed(seed)
	h2.SetSeed(seed)
	hasher.Hash(&h1, "x")
	hasher.Hash(&h2, "x")
	if h1.Sum64() != h2.Sum64() || !hasher.Equal("x", "x") {
		t.Fatal("maphash.Hasher 协议失败")
	}
	// 1.24 strings.Lines 迭代器（单变量 range）
	lineCount := 0
	for line := range strings.Lines("a\nb\nc") {
		_ = line
		lineCount++
	}
	if lineCount != 3 {
		t.Fatalf("strings.Lines 失败: %d", lineCount)
	}
	// 1.25 sync.WaitGroup.Go
	var wg sync.WaitGroup
	var sum int
	var mu sync.Mutex
	for i := 1; i <= 5; i++ {
		i := i
		wg.Go(func() {
			mu.Lock()
			sum += i
			mu.Unlock()
		})
	}
	wg.Wait()
	if sum != 15 {
		t.Fatalf("WaitGroup.Go 失败: %d", sum)
	}
}

// 1.27 goroutineleak profile 已 GA（无采集时零开销）。
func TestGo127GoroutineLeakProfileAvailable(t *testing.T) {
	if pprof.Lookup("goroutineleak") == nil {
		t.Fatal("Go 1.27 应默认提供 goroutineleak profile")
	}
}

// 1.25 testing/synctest：虚拟时钟，不需要真实 sleep 就能验证超时/重试逻辑。
func TestSynctestVirtualClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		done := make(chan struct{})
		go func() {
			time.Sleep(30 * time.Second)
			close(done)
		}()
		synctest.Wait()              // 等待子 goroutine 阻塞在虚拟计时器上
		time.Sleep(30 * time.Second) // bubble 主 goroutine 推进虚拟时钟
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("虚拟时钟未推进")
		}
		if elapsed := time.Since(start); elapsed < 30*time.Second {
			t.Fatalf("虚拟时钟语义异常: %s", elapsed)
		}
	})
}

// 1.24 testing.B.Loop（1.26 起不再阻止内联）用于所有新 benchmark。
func BenchmarkCanonicalJSON(b *testing.B) {
	payload := map[string]any{"a": 1, "b": []any{"x", "y"}, "c": map[string]any{"d": true}}
	for b.Loop() {
		if _, err := contract.CanonicalJSON(payload); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkIDs(b *testing.B) {
	for b.Loop() {
		_ = contract.NewID()
	}
}

// 保持 context 引用，验证 1.24 T.Context 可用。
func TestTContext(t *testing.T) {
	if t.Context() == nil {
		t.Fatal("T.Context 为空")
	}
	select {
	case <-t.Context().Done():
		t.Fatal("测试运行期间 context 不应被取消")
	default:
	}
	_ = context.Background()
}

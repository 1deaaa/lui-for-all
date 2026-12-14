// Package clock 提供可注入的时间源，让过期、超时与恢复逻辑可在测试中确定性验证。
package clock

import (
	"sync"
	"time"
)

// Clock 抽象时间源。
type Clock interface {
	Now() time.Time
}

// Real 是生产环境的时间源。
type Real struct{}

// Now 返回当前 UTC 时间。
func (Real) Now() time.Time { return time.Now().UTC() }

// Fake 是测试用的可控时间源。
type Fake struct {
	mu  sync.Mutex
	now time.Time
}

// NewFake 构造一个从指定时间开始的假时钟。
func NewFake(t time.Time) *Fake { return &Fake{now: t.UTC()} }

// Now 返回当前假时间。
func (f *Fake) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

// Advance 推进假时间。
func (f *Fake) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

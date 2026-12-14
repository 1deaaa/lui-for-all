package store_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/store"
	"lui-for-all/backend/internal/store/memory"
)

// 本测试在 go test -race 下验证：事件序号分配、去重键与幂等占用在并发下不产生数据竞争。
func TestConcurrentEventsAndIdempotency(t *testing.T) {
	ctx := context.Background()
	f := store.New(memory.New())
	const writers = 40
	var wg sync.WaitGroup
	for i := range writers {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, err := f.AppendEvent(ctx, contract.TaskEvent{
				TaskRunID: "run-c", Type: contract.EventTaskProgress,
				DedupKey: fmt.Sprintf("dedup-%d", n),
				Payload:  map[string]any{"n": n},
			})
			if err != nil {
				t.Errorf("并发写事件失败: %v", err)
			}
		}(i)
	}
	wg.Wait()
	events, err := f.ListEvents(ctx, "run-c", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != writers {
		t.Fatalf("并发事件丢失: %d/%d", len(events), writers)
	}
	for i, e := range events {
		if e.Seq != int64(i+1) {
			t.Fatalf("事件序号不连续: 第 %d 条 seq=%d", i, e.Seq)
		}
	}
	var acquired int64
	for range writers {
		wg.Go(func() {
			_, ok, err := f.Claim(ctx, "same-key", "run-c", "step", now())
			if err != nil {
				t.Errorf("并发占用失败: %v", err)
				return
			}
			if ok {
				atomic.AddInt64(&acquired, 1)
			}
		})
	}
	wg.Wait()
	if acquired != 1 {
		t.Fatalf("同一幂等键只能被占用一次，实际 %d", acquired)
	}
}

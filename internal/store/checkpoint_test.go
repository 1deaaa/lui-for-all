package store_test

import (
	"context"
	"path/filepath"
	"testing"

	"lui-for-all/backend/internal/store"
	"lui-for-all/backend/internal/store/memory"
	"lui-for-all/backend/internal/store/wal"
)

// 检查点必须能跨进程存活：Eino 图的中断恢复依赖它。
func TestCheckpointPersistsAcrossWALRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lui.wal")
	ctx := context.Background()

	engine, err := wal.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	f := store.New(engine)
	if _, ok, err := f.GetCheckpoint(ctx, "cp-1"); err != nil || ok {
		t.Fatalf("空库不应有检查点: %v %v", ok, err)
	}
	if err := f.PutCheckpoint(ctx, "cp-1", []byte("state-A")); err != nil {
		t.Fatal(err)
	}
	if err := f.PutCheckpoint(ctx, "cp-1", []byte("state-B")); err != nil {
		t.Fatal(err)
	}
	raw, ok, err := f.GetCheckpoint(ctx, "cp-1")
	if err != nil || !ok || string(raw) != "state-B" {
		t.Fatalf("检查点覆盖写失败: %q %v %v", raw, ok, err)
	}
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}

	// 重启：重放 WAL 后检查点必须仍在。
	engine2, err := wal.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine2.Close() })
	f2 := store.New(engine2)
	raw, ok, err = f2.GetCheckpoint(ctx, "cp-1")
	if err != nil || !ok || string(raw) != "state-B" {
		t.Fatalf("重启后检查点丢失: %q %v %v", raw, ok, err)
	}
	if err := f2.DeleteCheckpoint(ctx, "cp-1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := f2.GetCheckpoint(ctx, "cp-1"); ok {
		t.Fatal("删除后不应再读到检查点")
	}
	if err := f2.PutCheckpoint(ctx, "", []byte("x")); err == nil {
		t.Fatal("空检查点 ID 必须被拒绝")
	}
}

// 内存引擎与 WAL 引擎必须对检查点保持同一语义（测试替身不能掩盖差异）。
func TestCheckpointSemanticsMemoryEngine(t *testing.T) {
	f := store.New(memory.New())
	ctx := context.Background()
	if err := f.PutCheckpoint(ctx, "cp", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	raw, ok, err := f.GetCheckpoint(ctx, "cp")
	if err != nil || !ok || string(raw) != "v1" {
		t.Fatalf("内存引擎检查点读写失败: %q %v %v", raw, ok, err)
	}
	// 返回值必须是副本：外部修改不得污染内部状态。
	raw[0] = 'X'
	again, _, _ := f.GetCheckpoint(ctx, "cp")
	if string(again) != "v1" {
		t.Fatal("检查点读取必须返回副本")
	}
}

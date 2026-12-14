package main

import (
	"net/http/httptest"
	"testing"

	"lui-for-all/backend/internal/app"
	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/execution"
	"lui-for-all/backend/internal/mcp"
	"lui-for-all/backend/internal/store"
	"lui-for-all/backend/internal/store/memory"
)

func TestVerifyHandshakeAgainstLocalServer(t *testing.T) {
	f := store.New(memory.New())
	a := app.NewService(f, clock.Real{}, &execution.FakeTransport{})
	srv := &mcp.Server{App: a, Token: "verify-token", Clock: clock.Real{}}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	if err := verify(ts.URL+"/mcp/", "verify-token"); err != nil {
		t.Fatalf("MCP 自检失败: %v", err)
	}
	if err := verify(ts.URL+"/mcp/", "wrong-token"); err == nil {
		t.Fatal("无效 token 的自检必须失败")
	}
}

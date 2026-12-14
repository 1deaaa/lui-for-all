package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"lui-for-all/backend/internal/httpserver"
)

func TestProbeSucceedsForHealthyURLs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	if err := probe([]string{srv.URL}); err != nil {
		t.Fatalf("健康 URL 探测失败: %v", err)
	}
	if err := probe([]string{"http://127.0.0.1:1/unreachable"}); err == nil {
		t.Fatal("不可达 URL 必须使探测失败")
	}
}

func TestRoutesCommandContract(t *testing.T) {
	routes := httpserver.Routes()
	if len(routes) != 90 {
		t.Fatalf("routes 子命令导出的契约应为 90 条（87 业务 + 3 文档），实际 %d", len(routes))
	}
	if err := printRoutes(); err != nil {
		t.Fatalf("routes 子命令失败: %v", err)
	}
}

package probe_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/probe"
)

func TestRunClassifiesStatusCodesAndRetries5xx(t *testing.T) {
	var flaky atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusOK)
		case "/forbidden":
			w.WriteHeader(http.StatusForbidden)
		case "/notfound":
			w.WriteHeader(http.StatusNotFound)
		case "/flaky/0":
			if flaky.Add(1) == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	svc := probe.NewService(srv.Client())
	svc.Interval = 0
	routes := []contract.RouteInfo{
		{RouteID: "GET:/ok", Method: "GET", Path: "/ok"},
		{RouteID: "GET:/forbidden", Method: "GET", Path: "/forbidden"},
		{RouteID: "GET:/notfound", Method: "GET", Path: "/notfound"},
		{RouteID: "GET:/flaky/{id}", Method: "GET", Path: "/flaky/{id}"},
	}
	summary, err := svc.Run(context.Background(), "p1", "role1", srv.URL, routes, map[string]string{"Authorization": "Bearer t"})
	if err != nil {
		t.Fatal(err)
	}
	if summary.RouteCount != 4 || summary.Status != "completed" {
		t.Fatalf("探测汇总错误: %+v", summary)
	}
	want := map[string]bool{"GET:/ok": true, "GET:/forbidden": false, "GET:/notfound": true, "GET:/flaky/{id}": true}
	for _, r := range summary.Results {
		if r.Accessible != want[r.RouteID] {
			t.Errorf("%s 可达性 = %v, want %v (status=%d)", r.RouteID, r.Accessible, want[r.RouteID], r.StatusCode)
		}
		if r.RouteID == "GET:/flaky/{id}" && r.Path != "/flaky/0" {
			t.Errorf("路径参数未替换: %s", r.Path)
		}
	}
	if flaky.Load() < 2 {
		t.Fatal("5xx 应重试一次")
	}
	if summary.AccessibleCount != 3 {
		t.Fatalf("可达计数错误: %d", summary.AccessibleCount)
	}
}

func TestLoginExtractsBearerAndCookie(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cookie-login" {
			http.SetCookie(w, &http.Cookie{Name: "sessionid", Value: "sess-1"})
			_, _ = fmt.Fprint(w, `{}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"data":{"access_token":"jwt-1"}}`)
	}))
	defer srv.Close()
	headers, err := probe.Login(context.Background(), srv.Client(), srv.URL, "POST:/login", "", "", "u", "p")
	if err != nil || headers["Authorization"] != "Bearer jwt-1" {
		t.Fatalf("Bearer 登录失败: %+v %v", headers, err)
	}
	cookies, err := probe.Login(context.Background(), srv.Client(), srv.URL, "POST:/cookie-login", "user", "pass", "u", "p")
	if err != nil || cookies["Cookie"] == "" {
		t.Fatalf("Cookie 登录失败: %+v %v", cookies, err)
	}
	if _, err := probe.Login(context.Background(), srv.Client(), srv.URL, "", "", "", "", ""); err == nil {
		t.Fatal("缺少登录路由应报错")
	}
}

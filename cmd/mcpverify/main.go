// Command mcpverify 对 MCP Streamable HTTP 端点做协议级契约自检。
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"time"

	"lui-for-all/backend/internal/app"
	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/execution"
	"lui-for-all/backend/internal/mcp"
	"lui-for-all/backend/internal/store"
	"lui-for-all/backend/internal/store/memory"
)

func main() {
	url := flag.String("url", "", "MCP 端点 URL，留空则启动离线内存自检")
	token := flag.String("token", os.Getenv("LUI_MCP_API_TOKEN"), "MCP Bearer token")
	flag.Parse()

	if *url == "" {
		facade := store.New(memory.New())
		c := clock.Real{}
		appSvc := app.NewService(facade, c, &execution.FakeTransport{})
		srv := &mcp.Server{App: appSvc, Token: "verify-token", Clock: c}
		ts := httptest.NewServer(srv)
		defer ts.Close()
		*url = ts.URL + "/mcp/"
		*token = "verify-token"
	}
	if err := verify(*url, *token); err != nil {
		fmt.Fprintln(os.Stderr, "MCP 契约自检失败:", err)
		os.Exit(1)
	}
	fmt.Println("MCP 契约自检通过：initialize / tools/list / tools/call")
}

func verify(url, token string) error {
	client := &http.Client{Timeout: 10 * time.Second}
	call := func(method string, params map[string]any, id int) (map[string]any, error) {
		body, err := contract.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": id, "method": method, "params": params,
		})
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%s 返回 %d: %s", method, resp.StatusCode, raw)
		}
		var out map[string]any
		if err := contract.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
		if errObj, ok := out["error"]; ok {
			return nil, fmt.Errorf("%s 返回错误: %v", method, errObj)
		}
		return out, nil
	}
	initResp, err := call("initialize", map[string]any{}, 1)
	if err != nil {
		return err
	}
	initResult, _ := initResp["result"].(map[string]any)
	if _, ok := initResult["serverInfo"]; !ok {
		return fmt.Errorf("initialize 缺少 serverInfo")
	}
	toolsResp, err := call("tools/list", map[string]any{}, 2)
	if err != nil {
		return err
	}
	result, _ := toolsResp["result"].(map[string]any)
	tools, _ := result["tools"].([]any)
	if len(tools) != 5 {
		return fmt.Errorf("tools/list 应返回 5 个工具，实际 %d", len(tools))
	}
	callResp, err := call("tools/call", map[string]any{
		"name": "list_projects", "arguments": map[string]any{},
	}, 3)
	if err != nil {
		return err
	}
	if callResp["result"] == nil {
		return fmt.Errorf("tools/call 缺少 result")
	}
	return nil
}

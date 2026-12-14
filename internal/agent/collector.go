package agent

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"lui-for-all/backend/internal/jsonx"
)

// 流式采集的硬上限，AI 不可覆盖（与 stream_collector.py 一致）。
const (
	MaxCollectDuration = 60 * time.Second
	MaxCollectEvents   = 500
	MaxEventSize       = 4096
	MaxResultSize      = 32000
	MaxCollectPages    = 20
	MaxCollectItems    = 500
)

// CollectResult 是流式采集结果。
type CollectResult struct {
	Status      string         `json:"status"` // collected | timeout | error
	EventsCount int            `json:"events_count"`
	DurationMS  int64          `json:"duration_ms"`
	Events      []any          `json:"events"`
	Summary     map[string]any `json:"summary"`
	SampleRatio float64        `json:"sample_ratio"`
	Pages       int            `json:"pages"`
	Items       int            `json:"items"`
}

// StreamCollector 采集 SSE 与分页接口，产出可注入 LLM 上下文的压缩摘要。
type StreamCollector struct {
	Client *http.Client
}

// NewStreamCollector 构造采集器。
func NewStreamCollector(client *http.Client) *StreamCollector {
	if client == nil {
		client = &http.Client{Timeout: 90 * time.Second}
	}
	return &StreamCollector{Client: client}
}

// Collect 按策略分派到 SSE / 分页 / 单次快照。
func (s *StreamCollector) Collect(ctx context.Context, target string, headers map[string]string, strategy CollectStrategy, params map[string]any) (CollectResult, error) {
	switch strategy.Mode {
	case "paginate":
		return s.collectPaginated(ctx, target, headers, strategy, params)
	case "snapshot":
		return s.collectSSE(ctx, target, headers, CollectStrategy{Mode: "event_count", MaxEvents: 1}, params)
	case "", "time_window", "event_count":
		return s.collectSSE(ctx, target, headers, strategy, params)
	default:
		return CollectResult{}, fmt.Errorf("不支持的 collect_strategy.mode %q", strategy.Mode)
	}
}

func (s *StreamCollector) collectSSE(ctx context.Context, target string, headers map[string]string, strategy CollectStrategy, params map[string]any) (CollectResult, error) {
	duration := time.Duration(strategy.DurationSeconds) * time.Second
	if duration <= 0 {
		duration = 10 * time.Second
	}
	if duration > MaxCollectDuration {
		duration = MaxCollectDuration
	}
	maxEvents := strategy.MaxEvents
	if maxEvents <= 0 {
		maxEvents = 100
	}
	if maxEvents > MaxCollectEvents {
		maxEvents = MaxCollectEvents
	}
	timeout := duration + 5*time.Second
	if strategy.TimeoutSeconds > 0 {
		timeout = time.Duration(strategy.TimeoutSeconds) * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	u, err := applyQuery(parseURL(target).Clone(), params) // Go 1.27 URL.Clone
	if err != nil {
		return CollectResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return CollectResult{}, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Accept", "text/event-stream")
	start := time.Now()
	resp, err := s.Client.Do(req)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return CollectResult{Status: "timeout", DurationMS: time.Since(start).Milliseconds()}, nil
		}
		return CollectResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return CollectResult{}, fmt.Errorf("流式接口返回 %d", resp.StatusCode)
	}
	result := CollectResult{Status: "collected", Events: []any{}, SampleRatio: 1}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
	deadline := start.Add(duration)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		event := parseSSEEvent(data)
		result.Events = append(result.Events, event)
		if len(result.Events) >= maxEvents || time.Now().After(deadline) {
			break
		}
	}
	if err := scanner.Err(); err != nil && ctx.Err() == context.DeadlineExceeded {
		result.Status = "timeout"
	}
	result.EventsCount = len(result.Events)
	result.DurationMS = time.Since(start).Milliseconds()
	result.Events, result.SampleRatio = compressEvents(result.Events)
	result.Summary = buildSummary(result.Events)
	return result, nil
}

func parseURL(raw string) *url.URL {
	u, _ := url.Parse(raw)
	if u == nil {
		return &url.URL{}
	}
	return u
}

// applyQuery 用 Go 1.27 的 URL.Clone 深拷贝，避免污染调用方持有的 URL。
func applyQuery(u *url.URL, params map[string]any) (*url.URL, error) {
	if u == nil {
		return nil, fmt.Errorf("URL 为空")
	}
	q := u.Query()
	for k, v := range params {
		q.Set(k, fmt.Sprint(v))
	}
	u.RawQuery = q.Encode()
	return u, nil
}

func parseSSEEvent(data string) any {
	if len(data) > MaxEventSize {
		return map[string]any{"_truncated": true, "size": len(data)}
	}
	var v any
	if err := jsonx.UnmarshalLax([]byte(data), &v); err != nil {
		return map[string]any{"raw": data}
	}
	return v
}

// compressEvents 超出结果上限时保留首 5 + 尾 5 + 中间均匀采样。
func compressEvents(events []any) ([]any, float64) {
	raw, _ := jsonx.Marshal(events)
	if len(raw) <= MaxResultSize {
		return events, 1
	}
	const keepEdge = 5
	budget := min(len(events), MaxCollectEvents)
	target := max(budget/4, 10)
	if target > len(events) {
		return events, 1
	}
	idx := map[int]bool{}
	for i := 0; i < keepEdge && i < len(events); i++ {
		idx[i] = true
	}
	for i := len(events) - keepEdge; i < len(events); i++ {
		if i >= 0 {
			idx[i] = true
		}
	}
	middle := target - len(idx)
	if middle > 0 {
		step := float64(len(events)) / float64(middle+1)
		for i := 1; i <= middle; i++ {
			pos := int(step * float64(i))
			if pos >= 0 && pos < len(events) {
				idx[pos] = true
			}
		}
	}
	keys := make([]int, 0, len(idx))
	for k := range idx {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, events[k])
	}
	clean, _ := jsonx.Marshal(out)
	for len(clean) > MaxResultSize && len(out) > 10 {
		out = out[:len(out)-1]
		clean, _ = jsonx.Marshal(out)
	}
	return out, float64(len(out)) / float64(len(events))
}

var cursorKeys = []string{"next_cursor", "next_page_token", "next_token", "cursor", "after", "next", "continuation_token"}
var itemsKeys = []string{"items", "data", "results", "records", "rows", "content"}

func (s *StreamCollector) collectPaginated(ctx context.Context, target string, headers map[string]string, strategy CollectStrategy, params map[string]any) (CollectResult, error) {
	maxPages := strategy.MaxPages
	if maxPages <= 0 {
		maxPages = 5
	}
	if maxPages > MaxCollectPages {
		maxPages = MaxCollectPages
	}
	maxItems := strategy.MaxItems
	if maxItems <= 0 {
		maxItems = 100
	}
	if maxItems > MaxCollectItems {
		maxItems = MaxCollectItems
	}
	timeout := time.Duration(strategy.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	result := CollectResult{Status: "collected", Events: []any{}, SampleRatio: 1}
	query := map[string]any{}
	maps.Copy(query, params)
	base := parseURL(target)
	for page := 0; page < maxPages; page++ {
		u, err := applyQuery(base.Clone(), query) // Go 1.27 URL.Clone
		if err != nil {
			return result, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return result, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := s.Client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				result.Status = "timeout"
				break
			}
			return result, err
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
		_ = resp.Body.Close()
		if readErr != nil {
			return result, readErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return result, fmt.Errorf("分页接口第 %d 页返回 %d", page+1, resp.StatusCode)
		}
		var decoded map[string]any
		if err := jsonx.UnmarshalLax(raw, &decoded); err != nil {
			result.Events = append(result.Events, map[string]any{"raw": string(raw)[:minInt(len(raw), 512)]})
			break
		}
		items := extractPageItems(decoded)
		for _, item := range items {
			if result.Items >= maxItems {
				break
			}
			result.Events = append(result.Events, item)
			result.Items++
		}
		result.Pages++
		if next := extractNextCursor(decoded); next != "" {
			query["cursor"] = next
		} else if hasNextPage(decoded) {
			query["page"] = page + 2
		} else {
			break
		}
		if result.Items >= maxItems {
			break
		}
	}
	result.EventsCount = len(result.Events)
	result.DurationMS = time.Since(start).Milliseconds()
	result.Events, result.SampleRatio = compressEvents(result.Events)
	result.Summary = buildSummary(result.Events)
	return result, nil
}

func extractPageItems(m map[string]any) []any {
	for _, k := range itemsKeys {
		if arr, ok := m[k].([]any); ok {
			return arr
		}
	}
	if nested, ok := m["data"].(map[string]any); ok {
		for _, k := range itemsKeys {
			if arr, ok := nested[k].([]any); ok {
				return arr
			}
		}
	}
	return nil
}

func extractNextCursor(m map[string]any) string {
	for _, k := range cursorKeys {
		if v, ok := m[k].(string); ok && v != "" {
			return v
		}
	}
	for _, holder := range []string{"pagination", "meta", "page_info", "paging"} {
		if nested, ok := m[holder].(map[string]any); ok {
			if v := extractNextCursor(nested); v != "" {
				return v
			}
		}
	}
	return ""
}

func hasNextPage(m map[string]any) bool {
	for _, k := range []string{"has_more", "has_next", "next_page"} {
		if v, ok := m[k].(bool); ok && v {
			return true
		}
	}
	if page, ok := m["page"].(float64); ok {
		if total, ok2 := m["total_pages"].(float64); ok2 {
			return page < total
		}
	}
	return false
}

// buildSummary 对采集到的对象数组做字段级统计（数值 min/max/avg，枚举去重）。
func buildSummary(events []any) map[string]any {
	numeric := map[string][]float64{}
	enums := map[string]map[string]bool{}
	count := 0
	for _, item := range events {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		count++
		for k, v := range obj {
			switch x := v.(type) {
			case float64:
				numeric[k] = append(numeric[k], x)
			case string:
				if enums[k] == nil {
					enums[k] = map[string]bool{}
				}
				enums[k][x] = true
			}
		}
	}
	out := map[string]any{"events": count, "fields": map[string]any{}}
	fields := out["fields"].(map[string]any)
	for k, values := range numeric {
		if len(values) == 0 {
			continue
		}
		minV, maxV, sum := values[0], values[0], 0.0
		for _, v := range values {
			if v < minV {
				minV = v
			}
			if v > maxV {
				maxV = v
			}
			sum += v
		}
		fields[k] = map[string]any{"count": len(values), "min": minV, "max": maxV, "avg": sum / float64(len(values))}
	}
	for k, values := range enums {
		if len(values) <= 20 {
			list := make([]string, 0, len(values))
			for v := range values {
				list = append(list, v)
			}
			sort.Strings(list)
			fields[k] = map[string]any{"unique_values": list}
		} else {
			fields[k] = map[string]any{"unique_count": len(values)}
		}
	}
	return out
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

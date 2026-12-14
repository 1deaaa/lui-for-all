package agent

import (
	"context"

	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/compose"

	"lui-for-all/backend/internal/contract"
)

// callbackHandler 通过 Eino 回调把图节点生命周期投影为可观测事件。
// 回调只做观测，不参与决策：任何回调失败都不能影响图的执行结果。
func (r *Runner) callbackHandler() callbacks.Handler {
	return callbacks.NewHandlerBuilder().
		OnStartFn(func(ctx context.Context, info *callbacks.RunInfo, _ callbacks.CallbackInput) context.Context {
			if info == nil || info.Name == "" {
				return ctx
			}
			r.emit(ctx, contract.EventTaskProgress, map[string]any{
				"phase": "node_start", "node": info.Name,
			})
			return ctx
		}).
		OnEndFn(func(ctx context.Context, info *callbacks.RunInfo, _ callbacks.CallbackOutput) context.Context {
			if info == nil || info.Name == "" {
				return ctx
			}
			r.emit(ctx, contract.EventNodeCompleted, map[string]any{
				"node": info.Name,
			})
			return ctx
		}).
		OnErrorFn(func(ctx context.Context, info *callbacks.RunInfo, err error) context.Context {
			if info == nil || info.Name == "" {
				return ctx
			}
			// 中断不是错误：Eino 用中断错误表达「挂起等待恢复」，不产生 error 事件。
			if _, ok := compose.ExtractInterruptInfo(err); ok {
				return ctx
			}
			r.emit(ctx, contract.EventTaskProgress, map[string]any{
				"phase": "node_error", "node": info.Name,
			})
			return ctx
		}).
		Build()
}

// Package trace implements integration with Go's trace package.
package trace

import (
	"context"
	"runtime/trace"
)

type ctxKey struct{}
type regionHolder struct {
	region *trace.Region
}

// Call runs call, a call into wasm named name, as a trace task, with
// regions for the time it spends in wasm and in host calls (which
// StartHostCall and EndHostCall delimit).
func Call(ctx context.Context, name string, call func(ctx context.Context) error) error {
	taskCtx, task := trace.NewTask(ctx, "wasmcall-"+name)
	defer task.End()

	region := trace.StartRegion(taskCtx, "wasm")
	holder := &regionHolder{region: region}
	taskCtx = context.WithValue(taskCtx, ctxKey{}, holder)
	defer func() {
		holder.region.End()
	}()

	return call(taskCtx)
}

// StartHostCall ends the wasm region of the call on ctx, if it is
// traced, and starts a host call's.
func StartHostCall(ctx context.Context) {
	rhAny := ctx.Value(ctxKey{})
	if rhAny == nil {
		return
	}
	regionHolder := rhAny.(*regionHolder)

	regionHolder.region.End()
	regionHolder.region = trace.StartRegion(ctx, "hostcall")
}

// EndHostCall ends the host call's region and resumes the wasm one.
func EndHostCall(ctx context.Context) {
	rhAny := ctx.Value(ctxKey{})
	if rhAny == nil {
		return
	}
	regionHolder := rhAny.(*regionHolder)

	regionHolder.region.End()
	regionHolder.region = trace.StartRegion(ctx, "wasm")
}

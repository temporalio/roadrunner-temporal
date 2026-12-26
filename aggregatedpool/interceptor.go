package aggregatedpool

import (
	"context"

	"github.com/temporalio/roadrunner-temporal/v6/api"
	"go.temporal.io/sdk/interceptor"
)

type workerInterceptor struct {
	interceptor.WorkerInterceptorBase
}

// NewWorkerInterceptor creates the built-in header context-bridging interceptor.
func NewWorkerInterceptor() interceptor.WorkerInterceptor {
	return &workerInterceptor{}
}

func (*workerInterceptor) InterceptActivity(_ context.Context, next interceptor.ActivityInboundInterceptor) interceptor.ActivityInboundInterceptor {
	return &activityInboundInterceptor{Next: next}
}

type activityInboundInterceptor struct {
	interceptor.ActivityInboundInterceptorBase
}

func (a *activityInboundInterceptor) ExecuteActivity(ctx context.Context, in *interceptor.ExecuteActivityInput) (any, error) {
	// Store Temporal headers under the RoadRunner context key before the SDK strips them.
	ctx = context.WithValue(ctx, api.HeaderContextKey, interceptor.Header(ctx))
	return a.Next.ExecuteActivity(ctx, in)
}

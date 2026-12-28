package helpers

import (
	"context"
	"slices"
	"sync"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/workflow"
)

const (
	FirstInterceptorName  = "temporal_test.first_interceptor"
	SecondInterceptorName = "temporal_test.second_interceptor"
)

// InterceptorCallRecorder records ordered activity and workflow interception calls in memory.
type InterceptorCallRecorder struct {
	mu    sync.Mutex
	calls []string
}

// Record appends an interception event label to the log.
func (r *InterceptorCallRecorder) Record(entry string) {
	r.mu.Lock()
	r.calls = append(r.calls, entry)
	r.mu.Unlock()
}

// Calls returns a snapshot copy of all recorded interception labels.
func (r *InterceptorCallRecorder) Calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

type recordingInterceptorPlugin struct {
	name     string
	label    string
	recorder *InterceptorCallRecorder
}

func (p *recordingInterceptorPlugin) Init(Configurer) error {
	return nil
}

func (p *recordingInterceptorPlugin) Name() string {
	return p.name
}

func (p *recordingInterceptorPlugin) WorkerInterceptor() interceptor.WorkerInterceptor {
	return &recordingWorkerInterceptor{
		label:    p.label,
		recorder: p.recorder,
	}
}

// FirstInterceptorPlugin is a distinct Endure plugin type for testing interceptor registration and order.
type FirstInterceptorPlugin struct {
	recordingInterceptorPlugin
}

// NewFirstInterceptorPlugin creates the first recording interceptor plugin.
func NewFirstInterceptorPlugin(recorder *InterceptorCallRecorder) *FirstInterceptorPlugin {
	return &FirstInterceptorPlugin{
		name:     FirstInterceptorName,
		label:    "first",
		recorder: recorder,
	}
}

// SecondInterceptorPlugin is a distinct Endure plugin type for testing interceptor registration and order.
type SecondInterceptorPlugin struct {
	recordingInterceptorPlugin
}

// NewSecondInterceptorPlugin creates the second recording interceptor plugin.
func NewSecondInterceptorPlugin(recorder *InterceptorCallRecorder) *SecondInterceptorPlugin {
	return &SecondInterceptorPlugin{
		name:     SecondInterceptorName,
		label:    "second",
		recorder: recorder,
	}
}

type recordingWorkerInterceptor struct {
	interceptor.WorkerInterceptorBase
	label    string
	recorder *InterceptorCallRecorder
}

func (w *recordingWorkerInterceptor) InterceptActivity(
	_ context.Context,
	next interceptor.ActivityInboundInterceptor,
) interceptor.ActivityInboundInterceptor {
	return &recordingActivityInbound{
		Next:     next,
		label:    w.label,
		recorder: w.recorder,
	}
}

func (w *recordingWorkerInterceptor) InterceptWorkflow(
	_ workflow.Context,
	next interceptor.WorkflowInboundInterceptor,
) interceptor.WorkflowInboundInterceptor {
	return &recordingWorkflowInbound{
		Next:     next,
		label:    w.label,
		recorder: w.recorder,
	}
}

type recordingActivityInbound struct {
	interceptor.ActivityInboundInterceptorBase
	label    string
	recorder *InterceptorCallRecorder
}

func (a *recordingActivityInbound) ExecuteActivity(ctx context.Context, in *interceptor.ExecuteActivityInput) (any, error) {
	info := activity.GetInfo(ctx)
	a.recorder.Record("activity:" + a.label + ":" + info.ActivityType.Name)
	return a.Next.ExecuteActivity(ctx, in)
}

type recordingWorkflowInbound struct {
	interceptor.WorkflowInboundInterceptorBase
	label    string
	recorder *InterceptorCallRecorder
}

func (w *recordingWorkflowInbound) ExecuteWorkflow(ctx workflow.Context, in *interceptor.ExecuteWorkflowInput) (any, error) {
	info := workflow.GetInfo(ctx)
	w.recorder.Record("workflow:" + w.label + ":" + info.WorkflowType.Name)
	return w.Next.ExecuteWorkflow(ctx, in)
}

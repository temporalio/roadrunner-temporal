package aggregatedpool

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	protocolV1 "github.com/roadrunner-server/api-go/v6/temporal/v1"
	"github.com/roadrunner-server/goridge/v4/pkg/frame"
	"github.com/roadrunner-server/goridge/v4/pkg/relay"
	"github.com/roadrunner-server/pool/v2/fsm"
	"github.com/roadrunner-server/pool/v2/payload"
	rrpool "github.com/roadrunner-server/pool/v2/pool"
	staticPool "github.com/roadrunner-server/pool/v2/pool/static_pool"
	"github.com/roadrunner-server/pool/v2/worker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/temporalio/roadrunner-temporal/v6/api"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	rrproto "github.com/temporalio/roadrunner-temporal/v6/internal/codec/proto"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/sdk/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	bindings "go.temporal.io/sdk/internalbindings"
	sdklog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	sdkworker "go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	pb "google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type countingMetricsHandler struct {
	mu     sync.Mutex
	gauges map[string][]float64
}

func (m *countingMetricsHandler) WithTags(map[string]string) client.MetricsHandler { return m }
func (m *countingMetricsHandler) Counter(string) client.MetricsCounter             { return noopMetric{} }

func (m *countingMetricsHandler) Timer(string) client.MetricsTimer { return noopMetric{} }

func (m *countingMetricsHandler) Gauge(name string) client.MetricsGauge {
	return recordingGauge{name: name, h: m}
}

func (m *countingMetricsHandler) values(name string) []float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.gauges[name])
}

type noopMetric struct{}

func (noopMetric) Inc(int64)            {}
func (noopMetric) Record(time.Duration) {}

type recordingGauge struct {
	name string
	h    *countingMetricsHandler
}

func (g recordingGauge) Update(v float64) {
	g.h.mu.Lock()
	defer g.h.mu.Unlock()
	if g.h.gauges == nil {
		g.h.gauges = make(map[string][]float64)
	}
	g.h.gauges[g.name] = append(g.h.gauges[g.name], v)
}

type fakeUpdateCallbacks struct {
	accepted       int
	rejectedErr    error
	completedVal   any
	completedErr   error
	completedCount int
}

func (f *fakeUpdateCallbacks) Accept() {
	f.accepted++
}

func (f *fakeUpdateCallbacks) Reject(err error) {
	f.rejectedErr = err
}

func (f *fakeUpdateCallbacks) Complete(success any, err error) {
	f.completedCount++
	f.completedVal = success
	f.completedErr = err
}

type customFailureConverter struct {
	converter.FailureConverter
	errorToFailureCalls int
	failureToErrorCalls int
}

func (c *customFailureConverter) ErrorToFailure(err error) *failurepb.Failure {
	c.errorToFailureCalls++
	return c.FailureConverter.ErrorToFailure(err)
}

func (c *customFailureConverter) FailureToError(f *failurepb.Failure) error {
	c.failureToErrorCalls++
	return c.FailureConverter.FailureToError(f)
}

type workflowTestEnv struct {
	bindings.WorkflowEnvironment

	now               time.Time
	replaying         bool
	runID             string
	metrics           client.MetricsHandler
	failureConverter  converter.FailureConverter
	dataConverter     converter.DataConverter
	bufferedUpdates   map[string][]func()
	queuedUpdateCalls int
	drainCalls        int

	cancelHandler func()
	signalHandler func(name string, input *commonpb.Payloads, header *commonpb.Header) error
	queryHandler  func(queryType string, queryArgs *commonpb.Payloads, header *commonpb.Header) (*commonpb.Payloads, error)
	updateHandler func(name string, id string, input *commonpb.Payloads, header *commonpb.Header, callbacks bindings.UpdateCallbacks)

	executeActivityFn   func(params bindings.ExecuteActivityParams, cb bindings.ResultHandler) bindings.ActivityID
	executeChildFn      func(params bindings.ExecuteWorkflowParams, cb bindings.ResultHandler, started func(bindings.WorkflowExecution, error))
	cancelChildCalls    []string
	cancelActivityCalls []bindings.ActivityID
	cancelTimerCalls    []bindings.TimerID
	newTimerFn          func(d time.Duration, opts workflow.TimerOptions, cb bindings.ResultHandler) *bindings.TimerID
	upsertedTypedSA     temporal.SearchAttributes
	completedPayloads   *commonpb.Payloads
	completedErr        error
	completedCount      int
}

func newWorkflowTestEnv() *workflowTestEnv {
	return &workflowTestEnv{
		now:              time.Date(2026, time.December, 26, 12, 0, 0, 0, time.UTC),
		runID:            "run-1",
		dataConverter:    converter.GetDefaultDataConverter(),
		failureConverter: temporal.GetDefaultFailureConverter(),
		bufferedUpdates:  make(map[string][]func()),
	}
}

func (e *workflowTestEnv) WorkflowInfo() *workflow.Info {
	return &workflow.Info{
		TaskQueueName:     "tq",
		WorkflowExecution: workflow.Execution{ID: "wf-1", RunID: e.runID},
	}
}

func (e *workflowTestEnv) Now() time.Time                            { return e.now }
func (e *workflowTestEnv) IsReplaying() bool                         { return e.replaying }
func (e *workflowTestEnv) GetMetricsHandler() client.MetricsHandler  { return e.metrics }
func (e *workflowTestEnv) GetDataConverter() converter.DataConverter { return e.dataConverter }

func (e *workflowTestEnv) GetFailureConverter() converter.FailureConverter { return e.failureConverter }

func (e *workflowTestEnv) TypedSearchAttributes() temporal.SearchAttributes {
	return temporal.NewSearchAttributes()
}
func (e *workflowTestEnv) GetCancellationReason() string   { return "" }
func (e *workflowTestEnv) RegisterCancelHandler(fn func()) { e.cancelHandler = fn }
func (e *workflowTestEnv) RegisterSignalHandler(fn func(string, *commonpb.Payloads, *commonpb.Header) error) {
	e.signalHandler = fn
}

func (e *workflowTestEnv) RegisterQueryHandler(fn func(string, *commonpb.Payloads, *commonpb.Header) (*commonpb.Payloads, error)) {
	e.queryHandler = fn
}

func (e *workflowTestEnv) RegisterUpdateHandler(fn func(string, string, *commonpb.Payloads, *commonpb.Header, bindings.UpdateCallbacks)) {
	e.updateHandler = fn
}

func (e *workflowTestEnv) QueueUpdate(name string, f func()) {
	e.queuedUpdateCalls++
	e.bufferedUpdates[name] = append(e.bufferedUpdates[name], f)
}

func (e *workflowTestEnv) HandleQueuedUpdates(name string) {
	for _, fn := range e.bufferedUpdates[name] {
		fn()
	}
	delete(e.bufferedUpdates, name)
}

func (e *workflowTestEnv) DrainUnhandledUpdates() bool {
	e.drainCalls++
	drained := false
	for name, fns := range e.bufferedUpdates {
		for _, fn := range fns {
			fn()
			drained = true
		}
		delete(e.bufferedUpdates, name)
	}
	return drained
}

func (e *workflowTestEnv) ExecuteActivity(params bindings.ExecuteActivityParams, cb bindings.ResultHandler) bindings.ActivityID {
	if e.executeActivityFn != nil {
		return e.executeActivityFn(params, cb)
	}
	return bindings.ActivityID{}
}

func (e *workflowTestEnv) RequestCancelActivity(id bindings.ActivityID) {
	e.cancelActivityCalls = append(e.cancelActivityCalls, id)
}

func (e *workflowTestEnv) ExecuteChildWorkflow(params bindings.ExecuteWorkflowParams, cb bindings.ResultHandler, started func(bindings.WorkflowExecution, error)) {
	if e.executeChildFn != nil {
		e.executeChildFn(params, cb, started)
	}
}

func (e *workflowTestEnv) RequestCancelChildWorkflow(_ string, workflowID string, _ string) {
	e.cancelChildCalls = append(e.cancelChildCalls, workflowID)
}

func (e *workflowTestEnv) NewTimer(d time.Duration, opts workflow.TimerOptions, _ []*sdk.EventGroupMarker, cb bindings.ResultHandler) *bindings.TimerID {
	if e.newTimerFn != nil {
		return e.newTimerFn(d, opts, cb)
	}
	if d <= 0 {
		cb(nil, nil)
		return nil
	}
	return &bindings.TimerID{}
}

func (e *workflowTestEnv) RequestCancelTimer(id bindings.TimerID) {
	e.cancelTimerCalls = append(e.cancelTimerCalls, id)
}

func (e *workflowTestEnv) UpsertTypedSearchAttributes(sa temporal.SearchAttributes, _ []*sdk.EventGroupMarker) error {
	e.upsertedTypedSA = sa
	return nil
}

func (e *workflowTestEnv) Complete(result *commonpb.Payloads, err error) {
	e.completedCount++
	e.completedPayloads = result
	e.completedErr = err
}

type scriptedPool struct {
	api.Pool

	workersCalls atomic.Int64
	execCalls    atomic.Int64
	lastCtx      context.Context
	execFn       func(ctx context.Context, p *payload.Payload, stopCh chan struct{}) (chan *staticPool.PExec, error)
}

func (p *scriptedPool) Workers() []*worker.Process {
	p.workersCalls.Add(1)
	return nil
}

func (p *scriptedPool) QueueSize() uint64 { return 3 }

func (p *scriptedPool) Exec(ctx context.Context, pld *payload.Payload, stopCh chan struct{}) (chan *staticPool.PExec, error) {
	p.execCalls.Add(1)
	p.lastCtx = ctx
	if p.execFn != nil {
		return p.execFn(ctx, pld, stopCh)
	}
	ch := make(chan *staticPool.PExec)
	close(ch)
	return ch, nil
}

// TestWorkflow_UpdatesPreserveExactArrivalOrder verifies B2: mixed and interleaved updates dispatch
// in exact arrival order without calling QueueUpdate or relying on map iteration.
func TestWorkflow_UpdatesPreserveExactArrivalOrder(t *testing.T) {
	for range 20 {
		env := newWorkflowTestEnv()
		recCodec := &recordingCodec{flushErr: errors.New("stop")}
		pool := &scriptedPool{}

		factory := NewWorkflowDefinition(recCodec, nil, pool, slog.New(slog.NewTextHandler(io.Discard, nil)))
		wp := factory.NewWorkflowDefinition().(*Workflow)
		wp.Execute(env, nil, nil)
		wp.mq.Flush()

		expected := []string{"u1", "u2", "u3", "u4", "u5"}
		names := []string{"alpha", "beta", "gamma", "alpha", "beta"}
		for i, id := range expected {
			wp.handleUpdate(names[i], id, nil, nil, &fakeUpdateCallbacks{})
		}

		require.Zero(t, env.queuedUpdateCalls, "handleUpdate must not queue updates by name in WorkflowEnvironment")

		flushed := runTaskExpectFlush(t, wp, recCodec)
		require.Len(t, flushed, len(expected))

		gotIDs := make([]string, 0, len(flushed))
		for _, m := range flushed {
			cmd, ok := m.Command.(*internal.InvokeUpdate)
			require.True(t, ok, "expected *internal.InvokeUpdate, got %T", m.Command)
			gotIDs = append(gotIDs, cmd.UpdateID)
		}
		require.Equal(t, expected, gotIDs)
	}
}

// TestWorkflow_InvokeUpdateReplayFlagAndValidationGuard verifies B4:
// InvokeUpdate sets Replay: env.IsReplaying(), and validation failure during replay keeps updateCompleteCb.
func TestWorkflow_InvokeUpdateReplayFlagAndValidationGuard(t *testing.T) {
	env := newWorkflowTestEnv()
	env.replaying = true
	recCodec := &recordingCodec{flushErr: errors.New("stop")}
	pool := &scriptedPool{}

	wp := NewWorkflowDefinition(recCodec, nil, pool, slog.New(slog.DiscardHandler)).NewWorkflowDefinition().(*Workflow)
	wp.Execute(env, nil, nil)
	wp.mq.Flush()

	cb := &fakeUpdateCallbacks{}
	wp.handleUpdate("myUpdate", "upd-1", nil, nil, cb)

	flushed := runTaskExpectFlush(t, wp, recCodec)
	require.Len(t, flushed, 1)
	cmd, ok := flushed[0].Command.(*internal.InvokeUpdate)
	require.True(t, ok)
	require.True(t, cmd.Replay, "InvokeUpdate must forward env.IsReplaying() to sdk-php")

	// Replay receives UpdateValidated with failure: must accept and retain updateCompleteCb.
	require.NoError(t, wp.handleMessage(&internal.Message{
		ID:      10,
		Command: &internal.UpdateValidated{ID: "upd-1"},
		Failure: &failurepb.Failure{Message: "validator changed"},
	}))
	require.Equal(t, 1, cb.accepted)
	require.NoError(t, cb.rejectedErr)

	// Subsequent UpdateCompleted must still reach the completion callback.
	outPayloads, err := converter.GetDefaultDataConverter().ToPayloads("ok")
	require.NoError(t, err)
	require.NoError(t, wp.handleMessage(&internal.Message{
		ID:       11,
		Command:  &internal.UpdateCompleted{ID: "upd-1"},
		Payloads: outPayloads,
	}))
	require.Equal(t, 1, cb.completedCount)
	require.NoError(t, cb.completedErr)
	require.Equal(t, outPayloads, cb.completedVal)
}

// TestWorkflow_ExecuteChildWorkflow_EarlyCancelDefersUntilStarted verifies B13.
func TestWorkflow_ExecuteChildWorkflow_EarlyCancelDefersUntilStarted(t *testing.T) {
	t.Run("cancel before started defers RequestCancelChildWorkflow until started", func(t *testing.T) {
		env := newWorkflowTestEnv()
		var gotStarted func(bindings.WorkflowExecution, error)
		env.executeChildFn = func(_ bindings.ExecuteWorkflowParams, _ bindings.ResultHandler, started func(bindings.WorkflowExecution, error)) {
			gotStarted = started
		}

		wp := NewWorkflowDefinition(nil, nil, &scriptedPool{}, slog.New(slog.DiscardHandler)).NewWorkflowDefinition().(*Workflow)
		wp.Execute(env, nil, nil)
		wp.mq.Flush()

		require.NoError(t, wp.handleMessage(&internal.Message{
			ID: 20,
			Command: &internal.ExecuteChildWorkflow{
				Name:    "ChildWf",
				Options: bindings.WorkflowOptions{WorkflowID: "child-1", Namespace: "ns"},
			},
		}))

		// Cancel while StartChildWorkflowExecution is still in flight: must NOT call RequestCancelChildWorkflow yet.
		require.NoError(t, wp.canceller.Cancel(20))
		require.Empty(t, env.cancelChildCalls)
		require.Empty(t, wp.mq.Messages(), "must not prematurely resolve child workflow promises while start is in flight")

		// Once ChildWorkflowExecutionStarted fires, the deferred cancellation runs on the workflow task.
		gotStarted(bindings.WorkflowExecution{ID: "child-1", RunID: "child-run-1"}, nil)
		// Run queued callbacks via OnWorkflowTaskStarted (mq is empty unless listener pushed).
		wp.mq.Flush()
		wp.OnWorkflowTaskStarted(time.Second)

		require.Equal(t, []string{"child-1"}, env.cancelChildCalls)
	})

	t.Run("child completing in same task after early cancel skips RequestCancelChildWorkflow", func(t *testing.T) {
		env := newWorkflowTestEnv()
		var gotComplete bindings.ResultHandler
		var gotStarted func(bindings.WorkflowExecution, error)
		env.executeChildFn = func(_ bindings.ExecuteWorkflowParams, cb bindings.ResultHandler, started func(bindings.WorkflowExecution, error)) {
			gotComplete = cb
			gotStarted = started
		}

		recCodec := &recordingCodec{flushErr: errors.New("stop")}
		wp := NewWorkflowDefinition(recCodec, nil, &scriptedPool{}, slog.New(slog.DiscardHandler)).NewWorkflowDefinition().(*Workflow)
		wp.Execute(env, nil, nil)
		wp.mq.Flush()

		require.NoError(t, wp.handleMessage(&internal.Message{
			ID: 25,
			Command: &internal.ExecuteChildWorkflow{
				Name:    "ChildWf",
				Options: bindings.WorkflowOptions{WorkflowID: "child-fast", Namespace: "ns"},
			},
		}))
		require.NoError(t, wp.canceller.Cancel(25))

		// Both started and completed arrive before OnWorkflowTaskStarted.
		gotStarted(bindings.WorkflowExecution{ID: "child-fast", RunID: "child-run-fast"}, nil)
		gotComplete(nil, nil)
		_ = runTaskExpectFlush(t, wp, recCodec)

		require.Empty(t, env.cancelChildCalls, "must not cancel a child workflow that already completed")
	})

	t.Run("inline failure without startedHandler still unblocks GetChildWorkflowExecution and skips canceller", func(t *testing.T) {
		env := newWorkflowTestEnv()
		inlineErr := errors.New("metadata encode failed")
		env.executeChildFn = func(_ bindings.ExecuteWorkflowParams, cb bindings.ResultHandler, _ func(bindings.WorkflowExecution, error)) {
			cb(nil, inlineErr)
		}

		recCodec := &recordingCodec{flushErr: errors.New("stop")}
		wp := NewWorkflowDefinition(recCodec, nil, &scriptedPool{}, slog.New(slog.DiscardHandler)).NewWorkflowDefinition().(*Workflow)
		wp.Execute(env, nil, nil)
		wp.mq.Flush()

		wp.pipeline = []*internal.Message{
			{
				ID: 30,
				Command: &internal.ExecuteChildWorkflow{
					Name:    "ChildWf",
					Options: bindings.WorkflowOptions{WorkflowID: "child-err", Namespace: "ns"},
				},
			},
			{
				ID:      31,
				Command: &internal.GetChildWorkflowExecution{ID: 30},
			},
		}

		flushed := runTaskExpectFlush(t, wp, recCodec)
		require.Len(t, flushed, 2)
		require.Equal(t, uint64(30), flushed[0].ID)
		require.NotNil(t, flushed[0].Failure)
		require.Equal(t, uint64(31), flushed[1].ID)
		require.NotNil(t, flushed[1].Failure)
		require.Contains(t, flushed[1].Failure.GetMessage(), inlineErr.Error())

		// Canceling after inline failure must be a no-op (no canceller registered).
		require.NoError(t, wp.canceller.Cancel(30))
		require.Empty(t, env.cancelChildCalls)
	})
}

// TestWorkflow_UpsertTypedSearchAttributes_Int64Precision verifies B32: exact int64 values above 2^53.
func TestWorkflow_UpsertTypedSearchAttributes_Int64Precision(t *testing.T) {
	const bigInt int64 = 9007199254740993 // 2^53 + 1

	rawJSON := `{"search_attributes":{"big":{"type":"int64","operation":"set","value":9007199254740993}}}`
	var cmd internal.UpsertWorkflowTypedSearchAttributes
	require.NoError(t, json.Unmarshal([]byte(rawJSON), &cmd))

	env := newWorkflowTestEnv()
	wp := NewWorkflowDefinition(nil, nil, &scriptedPool{}, slog.New(slog.DiscardHandler)).NewWorkflowDefinition().(*Workflow)
	wp.Execute(env, nil, nil)

	require.NoError(t, wp.handleMessage(&internal.Message{
		ID:      1,
		Command: &cmd,
	}))

	got, ok := env.upsertedTypedSA.GetInt64(temporal.NewSearchAttributeKeyInt64("big"))
	require.True(t, ok, "int64 search attribute must be set")
	require.Equal(t, bigInt, got)
}

// TestWorkflow_Execute_DoesNotMutateInputPayloads verifies B35 via WorkflowReplayer.
func TestWorkflow_Execute_DoesNotMutateInputPayloads(t *testing.T) {
	dc := converter.GetDefaultDataConverter()
	p1, err := dc.ToPayload("arg1")
	require.NoError(t, err)
	lastP, err := dc.ToPayload("last")
	require.NoError(t, err)

	origBacking := make([]*commonpb.Payload, 1, 4)
	origBacking[0] = p1
	input := &commonpb.Payloads{Payloads: origBacking}

	var startBatch []*internal.Message
	captureCodec := &captureEncodeCodec{encodeErr: errors.New("stop")}
	wfDef := NewWorkflowDefinition(captureCodec, nil, &scriptedPool{}, slog.New(slog.DiscardHandler))

	replayer, err := sdkworker.NewWorkflowReplayerWithOptions(sdkworker.WorkflowReplayerOptions{})
	require.NoError(t, err)
	replayer.RegisterWorkflowWithOptions(wfDef, workflow.RegisterOptions{Name: "CronWf"})

	now := timestamppb.Now()
	hist := &historypb.History{
		Events: []*historypb.HistoryEvent{
			{
				EventId:   1,
				EventTime: now,
				EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
				Attributes: &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{
					WorkflowExecutionStartedEventAttributes: &historypb.WorkflowExecutionStartedEventAttributes{
						WorkflowType:         &commonpb.WorkflowType{Name: "CronWf"},
						TaskQueue:            &taskqueuepb.TaskQueue{Name: "tq"},
						Input:                input,
						LastCompletionResult: &commonpb.Payloads{Payloads: []*commonpb.Payload{lastP}},
					},
				},
			},
			{
				EventId:   2,
				EventTime: now,
				EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED,
				Attributes: &historypb.HistoryEvent_WorkflowTaskScheduledEventAttributes{
					WorkflowTaskScheduledEventAttributes: &historypb.WorkflowTaskScheduledEventAttributes{
						TaskQueue: &taskqueuepb.TaskQueue{Name: "tq"},
					},
				},
			},
			{
				EventId:   3,
				EventTime: now,
				EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED,
				Attributes: &historypb.HistoryEvent_WorkflowTaskStartedEventAttributes{
					WorkflowTaskStartedEventAttributes: &historypb.WorkflowTaskStartedEventAttributes{
						ScheduledEventId: 2,
					},
				},
			},
			{
				EventId:   4,
				EventTime: now,
				EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED,
				Attributes: &historypb.HistoryEvent_WorkflowTaskCompletedEventAttributes{
					WorkflowTaskCompletedEventAttributes: &historypb.WorkflowTaskCompletedEventAttributes{
						ScheduledEventId: 2,
						StartedEventId:   3,
					},
				},
			},
		},
	}

	_ = replayer.ReplayWorkflowHistory(sdklog.NewStructuredLogger(slog.New(slog.DiscardHandler)), hist)
	for _, m := range captureCodec.encoded {
		if _, ok := m.Command.(internal.StartWorkflow); ok {
			startBatch = append(startBatch, m)
		}
	}

	require.Len(t, input.Payloads, 1, "Execute must not mutate caller input.Payloads in place")
	require.Len(t, startBatch, 1)
	require.Len(t, startBatch[0].Payloads.GetPayloads(), 2)
}

// TestWorkflow_DrainPipeline_StopsAfterCompleteWorkflow verifies B36 and B18 pipeline clearing.
func TestWorkflow_DrainPipeline_StopsAfterCompleteWorkflow(t *testing.T) {
	// NewTimer(0) fires inline and sets pendingFlush = true before CompleteWorkflow or ContinueAsNew runs.
	for _, tc := range []struct {
		name string
		cmd  any
	}{
		{name: "CompleteWorkflow", cmd: &internal.CompleteWorkflow{}},
		{name: "ContinueAsNew", cmd: &internal.ContinueAsNew{Name: "NextWf"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newWorkflowTestEnv()
			recCodec := &recordingCodec{flushErr: errors.New("unexpected post-completion flush")}
			wp := NewWorkflowDefinition(recCodec, nil, &scriptedPool{}, slog.New(slog.DiscardHandler)).NewWorkflowDefinition().(*Workflow)
			wp.Execute(env, nil, nil)
			wp.mq.Flush()

			wp.pipeline = []*internal.Message{
				{ID: 1, Command: &internal.NewTimer{Milliseconds: 0}},
				{ID: 2, Command: tc.cmd},
				{ID: 3, Command: &internal.NewTimer{Milliseconds: 1000}},
			}

			require.NotPanics(t, func() {
				wp.OnWorkflowTaskStarted(time.Second)
			})
			require.Equal(t, 1, env.completedCount)
			require.False(t, recCodec.called, "drainPipeline must not flush after completion")
			require.Nil(t, wp.pipeline, "pipeline must be cleared when completed")
		})
	}
}

// TestWorkflow_NewTimerZeroSkipsCancellerAndFailureConverterUsed verifies B18 and B40.
func TestWorkflow_NewTimerZeroSkipsCancellerAndFailureConverterUsed(t *testing.T) {
	env := newWorkflowTestEnv()
	customFC := &customFailureConverter{FailureConverter: temporal.GetDefaultFailureConverter()}
	env.failureConverter = customFC

	recCodec := &recordingCodec{flushErr: errors.New("stop")}
	wp := NewWorkflowDefinition(recCodec, nil, &scriptedPool{}, slog.New(slog.DiscardHandler)).NewWorkflowDefinition().(*Workflow)
	wp.Execute(env, nil, nil)
	wp.mq.Flush()

	// Timer with d=0 returns nil TimerID; canceller must not register an entry.
	wp.pipeline = []*internal.Message{
		{ID: 50, Command: &internal.NewTimer{Milliseconds: 0}},
	}
	_ = runTaskExpectFlush(t, wp, recCodec)

	// Canceling ID 50 must not invoke RequestCancelTimer.
	require.NoError(t, wp.canceller.Cancel(50))
	require.Empty(t, env.cancelTimerCalls)

	// Panic command must use wp.env.GetFailureConverter().
	err := wp.handleMessage(&internal.Message{
		ID:      51,
		Command: &internal.Panic{},
		Failure: &failurepb.Failure{Message: "boom"},
	})
	require.Error(t, err)
	require.GreaterOrEqual(t, customFC.failureToErrorCalls, 1, "handleMessage must use wp.env.GetFailureConverter()")
}

// TestWorkflow_Close_BoundedTimeoutAndWorkflowMetricAndClearsValidateCb verifies B17 and B18.
func TestWorkflow_Close_BoundedTimeoutAndWorkflowMetricAndClearsValidateCb(t *testing.T) {
	env := newWorkflowTestEnv()
	mh := &countingMetricsHandler{}
	env.metrics = mh

	pool := &scriptedPool{
		execFn: func(ctx context.Context, _ *payload.Payload, _ chan struct{}) (chan *staticPool.PExec, error) {
			return nil, errors.New("pool closed")
		},
	}
	codec := rrproto.NewCodec(slog.New(slog.DiscardHandler), converter.GetDefaultDataConverter())

	wp := NewWorkflowDefinition(codec, nil, pool, slog.New(slog.DiscardHandler)).NewWorkflowDefinition().(*Workflow)
	wp.Execute(env, nil, nil)
	wp.updateValidateCb["upd-1"] = func(*internal.Message) {}

	wp.Close()

	require.Zero(t, env.drainCalls, "Close must not call DrainUnhandledUpdates")
	require.Empty(t, wp.updateValidateCb, "Close must clear updateValidateCb")
	require.NotNil(t, pool.lastCtx)
	_, hasDeadline := pool.lastCtx.Deadline()
	require.True(t, hasDeadline, "Close DestroyWorkflow must use a bounded timeout context")
	require.NotEmpty(t, mh.values(RrWorkflowsMetricName), "runCommand must record RrWorkflowsMetricName")
	require.Empty(t, mh.values(RrMetricName), "runCommand must not write to RrMetricName (activities gauge)")
}

// TestWorkflow_FlushQueueResolvesPIDOnceAndCancelBatchesFlush verifies PF1 and PF2.
func TestWorkflow_FlushQueueResolvesPIDOnceAndCancelBatchesFlush(t *testing.T) {
	env := newWorkflowTestEnv()
	pool := &scriptedPool{}
	recCodec := &recordingCodec{flushErr: errors.New("stop")}

	wp := NewWorkflowDefinition(recCodec, nil, pool, slog.New(slog.DiscardHandler)).NewWorkflowDefinition().(*Workflow)
	wp.Execute(env, nil, nil)

	// Push 5 commands into mq; Workers() must NOT be called during Push*, only once during flushQueue.
	for i := range 5 {
		wp.mq.PushResponse(uint64(i+10), nil, 0)
	}
	require.Zero(t, pool.workersCalls.Load(), "pushing messages must not call pool.Workers()")

	_ = runTaskExpectFlush(t, wp, recCodec)
	require.Equal(t, int64(1), pool.workersCalls.Load(), "flushQueue must resolve workflow worker PID once per batch")

	// Two Cancel commands in one batch must flush together in a single flushQueue call, not per command.
	wp.mq.Flush()
	wp.pipeline = []*internal.Message{
		{ID: 100, Command: &internal.Cancel{CommandIDs: []uint64{1}}},
		{ID: 101, Command: &internal.Cancel{CommandIDs: []uint64{2}}},
	}
	flushed := runTaskExpectFlush(t, wp, recCodec)
	require.Len(t, flushed, 2, "multiple Cancel commands in one batch must flush together")
	assert.Equal(t, uint64(100), flushed[0].ID)
	assert.Equal(t, uint64(101), flushed[1].ID)
}

// TestReadResponse_StreamFrameDoesNotPanicOnClosedStopCh verifies PF2 safety constraint.
func TestReadResponse_StreamFrameDoesNotPanicOnClosedStopCh(t *testing.T) {
	ch := make(chan *staticPool.PExec, 1)
	close(ch)
	_, err := readResponse(ch, errWorkerEmptyResponse)
	require.ErrorIs(t, err, errWorkerEmptyResponse)

	// Also verify a real frame.STREAM response from staticPool does not panic on closedStopCh.
	streamPool := newTestStaticPool(t, func([]byte) ([]byte, byte) {
		return []byte("chunk"), frame.STREAM
	})
	codec := rrproto.NewCodec(slog.New(slog.DiscardHandler), converter.GetDefaultDataConverter())
	env := newWorkflowTestEnv()
	wp := NewWorkflowDefinition(codec, nil, streamPool, slog.New(slog.DiscardHandler)).NewWorkflowDefinition().(*Workflow)
	wp.Execute(env, nil, nil)

	_, queryErr := wp.handleQuery("stream", nil, nil)
	require.ErrorContains(t, queryErr, "streaming is not supported")
}

// TestHelperSleepProcess is a lightweight child process for real staticPool.Pool tests.
func TestHelperSleepProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

type inMemoryRelay struct {
	replyFn func(reqBody []byte) (replyBody []byte, flags byte)
	next    []byte
	flags   byte
	closed  atomic.Bool
}

var _ relay.Relay = (*inMemoryRelay)(nil)

func (r *inMemoryRelay) Send(fr *frame.Frame) error {
	if r.closed.Load() {
		return io.EOF
	}
	if fr.IsStop(fr.Header()) {
		r.next = nil
		r.flags = 0
		return nil
	}
	opts := fr.ReadOptions(fr.Header())
	body := fr.Payload()
	if len(opts) == 1 && int(opts[0]) <= len(body) {
		body = body[opts[0]:]
	}
	r.next, r.flags = r.replyFn(body)
	return nil
}

func (r *inMemoryRelay) Receive(fr *frame.Frame) error {
	if r.closed.Load() {
		return io.EOF
	}
	fr.WriteVersion(fr.Header(), frame.Version1)
	fr.WriteFlags(fr.Header(), 0)
	if r.flags&frame.STREAM != 0 {
		fr.SetStreamFlag(fr.Header())
	} else {
		fr.Header()[10] = 0
	}
	fr.WriteOptions(fr.HeaderPtr(), 0)
	if len(r.next) > math.MaxUint32 {
		return errors.New("frame payload exceeds uint32")
	}
	fr.WritePayloadLen(fr.Header(), uint32(len(r.next))) //nolint:gosec // len(r.next) is non-negative and checked against math.MaxUint32 above
	fr.WritePayload(r.next)
	fr.WriteCRC(fr.Header())
	return nil
}

func (r *inMemoryRelay) Close() error {
	r.closed.Store(true)
	return nil
}

type inMemoryFactory struct {
	replyFn func(reqBody []byte) (replyBody []byte, flags byte)
	stdinW  []io.Closer
}

func (f *inMemoryFactory) SpawnWorkerWithContext(_ context.Context, cmd *exec.Cmd, opts ...worker.Options) (*worker.Process, error) {
	cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1")
	inPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	f.stdinW = append(f.stdinW, inPipe)

	w, err := worker.InitBaseWorker(cmd, opts...)
	if err != nil {
		_ = inPipe.Close()
		return nil, err
	}
	if err := w.Start(); err != nil {
		_ = inPipe.Close()
		return nil, err
	}
	w.AttachRelay(&inMemoryRelay{replyFn: f.replyFn})
	w.State().Transition(fsm.StateReady)
	return w, nil
}

func (f *inMemoryFactory) Close() error {
	for _, c := range f.stdinW {
		_ = c.Close()
	}
	return nil
}

func newTestStaticPool(t *testing.T, replyFn func(reqBody []byte) (replyBody []byte, flags byte)) *staticPool.Pool {
	t.Helper()
	factory := &inMemoryFactory{replyFn: replyFn}
	p, err := staticPool.NewPool(
		t.Context(),
		func([]string) *exec.Cmd {
			return exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestHelperSleepProcess$") //nolint:gosec // re-exec current test binary for staticPool helper process
		},
		factory,
		&rrpool.Config{
			NumWorkers:      1,
			AllocateTimeout: 5 * time.Second,
			DestroyTimeout:  100 * time.Millisecond,
			Command:         []string{"helper"},
		},
		slog.New(slog.DiscardHandler),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = factory.Close()
		p.Destroy(context.Background())
	})
	return p
}

func marshalProtoFrame(t *testing.T, msgs ...*protocolV1.Message) []byte {
	t.Helper()
	b, err := pb.Marshal(&protocolV1.Frame{Messages: msgs})
	require.NoError(t, err)
	return b
}

// TestWorkflow_HandleQuery_PreservesApplicationFailure verifies B14.
func TestWorkflow_HandleQuery_PreservesApplicationFailure(t *testing.T) {
	detail, err := converter.GetDefaultDataConverter().ToPayload("detail-info")
	require.NoError(t, err)

	replyBytes := marshalProtoFrame(t, &protocolV1.Message{
		Id: 1,
		Failure: &failurepb.Failure{
			Message: "invalid workflow state",
			FailureInfo: &failurepb.Failure_ApplicationFailureInfo{
				ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{
					Type:         "InvalidStateError",
					NonRetryable: true,
					Details:      &commonpb.Payloads{Payloads: []*commonpb.Payload{detail}},
				},
			},
		},
	})

	pool := newTestStaticPool(t, func([]byte) ([]byte, byte) {
		return replyBytes, 0
	})
	codec := rrproto.NewCodec(slog.New(slog.DiscardHandler), converter.GetDefaultDataConverter())
	env := newWorkflowTestEnv()
	wp := NewWorkflowDefinition(codec, nil, pool, slog.New(slog.DiscardHandler)).NewWorkflowDefinition().(*Workflow)
	wp.Execute(env, nil, nil)

	_, queryErr := wp.handleQuery("state", nil, nil)
	require.Error(t, queryErr)

	appErr, ok := errors.AsType[*temporal.ApplicationError](queryErr)
	require.True(t, ok, "handleQuery must return unwrapped *temporal.ApplicationError, got %T: %v", queryErr, queryErr)
	assert.Equal(t, "InvalidStateError", appErr.Type())
	assert.Equal(t, "invalid workflow state", appErr.Message())
	assert.True(t, appErr.NonRetryable())
	var gotDetail string
	require.NoError(t, appErr.Details(&gotDetail))
	assert.Equal(t, "detail-info", gotDetail)
}

// TestWorkflow_StackTrace_ReportsFailure verifies B40.
func TestWorkflow_StackTrace_ReportsFailure(t *testing.T) {
	replyBytes := marshalProtoFrame(t, &protocolV1.Message{
		Id:      1,
		Failure: &failurepb.Failure{Message: "workflow process missing"},
	})

	pool := newTestStaticPool(t, func([]byte) ([]byte, byte) {
		return replyBytes, 0
	})
	codec := rrproto.NewCodec(slog.New(slog.DiscardHandler), converter.GetDefaultDataConverter())
	env := newWorkflowTestEnv()
	wp := NewWorkflowDefinition(codec, nil, pool, slog.New(slog.DiscardHandler)).NewWorkflowDefinition().(*Workflow)
	wp.Execute(env, nil, nil)

	trace := wp.StackTrace()
	assert.Contains(t, trace, "workflow process missing")
}

func TestWorkflow_ExecuteChildWorkflow_LateGetExecutionResolvesAfterCompletion(t *testing.T) {
	env := newWorkflowTestEnv()
	var gotComplete bindings.ResultHandler
	var gotStarted func(bindings.WorkflowExecution, error)
	env.executeChildFn = func(_ bindings.ExecuteWorkflowParams, cb bindings.ResultHandler, started func(bindings.WorkflowExecution, error)) {
		gotComplete = cb
		gotStarted = started
	}

	wp := NewWorkflowDefinition(nil, nil, &scriptedPool{}, slog.New(slog.DiscardHandler)).NewWorkflowDefinition().(*Workflow)
	wp.Execute(env, nil, nil)
	wp.mq.Flush()
	wp.inLoop.Store(true)

	require.NoError(t, wp.handleMessage(&internal.Message{
		ID: 40,
		Command: &internal.ExecuteChildWorkflow{
			Name:    "ChildWf",
			Options: bindings.WorkflowOptions{WorkflowID: "child-done", Namespace: "ns"},
		},
	}))

	// Child starts and completes before PHP sends GetChildWorkflowExecution.
	gotStarted(bindings.WorkflowExecution{ID: "child-done", RunID: "child-run-done"}, nil)
	gotComplete(nil, nil)
	wp.mq.Flush()

	require.NoError(t, wp.handleMessage(&internal.Message{
		ID:      41,
		Command: &internal.GetChildWorkflowExecution{ID: 40},
	}))

	msgs := wp.mq.Messages()
	require.Len(t, msgs, 1)
	assert.Equal(t, uint64(41), msgs[0].ID)
	assert.Nil(t, msgs[0].Failure)

	var exec bindings.WorkflowExecution
	require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(msgs[0].Payloads, &exec))
	assert.Equal(t, "child-done", exec.ID)
	assert.Equal(t, "child-run-done", exec.RunID)
}

func TestWorkflow_ExecuteNexusOperation_LateGetStartedResolvesAfterCompletion(t *testing.T) {
	resultPayload, err := converter.GetDefaultDataConverter().ToPayload("sync-ok")
	require.NoError(t, err)

	var gotComplete func(*commonpb.Payload, error)
	var gotStarted func(string, error)
	env := &stubNexusWorkflowEnv{
		executeFn: func(_ bindings.ExecuteNexusOperationParams, cb func(*commonpb.Payload, error), started func(string, error)) int64 {
			gotComplete = cb
			gotStarted = started
			return 88
		},
	}
	wp := newTestNexusWorkflow(env)

	require.NoError(t, wp.handleMessage(&internal.Message{
		ID: 80,
		Command: &internal.ExecuteNexusOperation{
			Endpoint:  "ep",
			Service:   "GreetingService",
			Operation: "greet",
			Options:   internal.NexusOperationOptions{CancellationType: int(workflow.NexusOperationCancellationTypeAbandon)},
		},
	}))

	// Sync operation starts and completes before PHP sends GetNexusOperationStarted.
	gotStarted("", nil)
	gotComplete(resultPayload, nil)

	_, stillTracked := wp.nexusAbandonOps[80]
	assert.False(t, stillTracked)

	require.NoError(t, wp.handleMessage(&internal.Message{
		ID:      81,
		Command: &internal.GetNexusOperationStarted{ID: 80},
	}))

	msgs := wp.mq.Messages()
	require.Len(t, msgs, 2)
	assert.Equal(t, uint64(80), msgs[0].ID)
	assert.Equal(t, uint64(81), msgs[1].ID)

	var envelope internal.NexusStartEnvelope
	require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(msgs[1].Payloads, &envelope))
	assert.False(t, envelope.Async)
	assert.Empty(t, envelope.Token)
}

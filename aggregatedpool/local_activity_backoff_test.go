package aggregatedpool

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/roadrunner-server/pool/v2/payload"
	"github.com/stretchr/testify/require"
	"github.com/temporalio/roadrunner-temporal/v6/api"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/sdk/v1"
	"go.temporal.io/sdk/converter"
	bindings "go.temporal.io/sdk/internalbindings"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

type backoffStubEnv struct {
	bindings.WorkflowEnvironment

	now              time.Time
	laCalls          int
	params           bindings.ExecuteLocalActivityParams
	laHandler        bindings.LocalActivityResultHandler
	laCancelCount    int
	canceledLA       *bindings.LocalActivityID
	timerCount       int
	timerDuration    time.Duration
	timerOptions     workflow.TimerOptions
	fireTimer        bindings.ResultHandler
	timerCancelCount int
	canceledTimer    *bindings.TimerID
	cancelTimerErr   error
}

func (e *backoffStubEnv) Now() time.Time { return e.now }

func (e *backoffStubEnv) IsReplaying() bool { return false }

func (e *backoffStubEnv) WorkflowInfo() *workflow.Info {
	return &workflow.Info{
		TaskQueueName:     "tq",
		WorkflowExecution: workflow.Execution{RunID: "run-1"},
	}
}

func (e *backoffStubEnv) GetDataConverter() converter.DataConverter {
	return converter.GetDefaultDataConverter()
}

func (e *backoffStubEnv) GetFailureConverter() converter.FailureConverter {
	return temporal.GetDefaultFailureConverter()
}

func (e *backoffStubEnv) NewTimer(d time.Duration, options workflow.TimerOptions, _ []*sdk.EventGroupMarker, handler bindings.ResultHandler) *bindings.TimerID {
	e.timerCount++
	e.timerDuration = d
	e.timerOptions = options
	e.fireTimer = handler
	return &bindings.TimerID{}
}

func (e *backoffStubEnv) ExecuteLocalActivity(params bindings.ExecuteLocalActivityParams, handler bindings.LocalActivityResultHandler) bindings.LocalActivityID {
	e.laCalls++
	e.params = params
	e.laHandler = handler
	return bindings.LocalActivityID{}
}

func (e *backoffStubEnv) RequestCancelLocalActivity(id bindings.LocalActivityID) {
	e.laCancelCount++
	e.canceledLA = &id
}

func (e *backoffStubEnv) RequestCancelTimer(id bindings.TimerID) {
	e.timerCancelCount++
	e.canceledTimer = &id
	if e.cancelTimerErr != nil && e.fireTimer != nil {
		e.fireTimer(nil, e.cancelTimerErr)
	}
}

type recordingCodec struct {
	api.Codec

	flushErr error
	called   bool
	flushed  []*internal.Message
}

func (c *recordingCodec) Encode(_ *internal.Context, _ *payload.Payload, msg ...*internal.Message) error {
	c.called = true
	c.flushed = slices.Clone(msg)
	return c.flushErr
}

func startLocalActivityWorkflow(t *testing.T, id uint64) (*Workflow, *backoffStubEnv, *recordingCodec) {
	t.Helper()

	env := &backoffStubEnv{
		now: time.Date(2026, time.December, 17, 15, 0, 0, 0, time.UTC),
	}
	codec := &recordingCodec{
		flushErr: errors.New("flush intercepted"),
	}
	wp := newCancelTestWorkflow(env)
	wp.codec = codec
	wp.pipeline = []*internal.Message{
		{
			ID:      id,
			Command: &internal.ExecuteLocalActivity{Name: "TestLA"},
		},
	}

	wp.OnWorkflowTaskStarted(time.Second)

	require.Equal(t, 1, env.laCalls)
	require.NotNil(t, env.laHandler)
	require.Equal(t, int32(1), env.params.Attempt)
	require.Equal(t, env.now, env.params.ScheduledTime)
	require.Empty(t, wp.callbacks)
	require.Empty(t, wp.mq.Messages())
	require.False(t, wp.inLoop.Load())

	return wp, env, codec
}

func scheduleLocalActivityBackoff(t *testing.T, id uint64, attempt int32, backoff time.Duration) (*Workflow, *backoffStubEnv, *recordingCodec) {
	t.Helper()

	wp, env, codec := startLocalActivityWorkflow(t, id)
	env.laHandler(&bindings.LocalActivityResultWrapper{
		Err:     errors.New("failed"),
		Attempt: attempt,
		Backoff: backoff,
	})
	require.Len(t, wp.callbacks, 1)
	require.Zero(t, env.timerCount)

	wp.OnWorkflowTaskStarted(time.Second)

	require.Empty(t, wp.callbacks)
	require.Empty(t, wp.mq.Messages())
	require.False(t, wp.inLoop.Load())
	require.Equal(t, 1, env.timerCount)
	require.Equal(t, backoff, env.timerDuration)
	require.Equal(t, "LocalActivity Backoff", env.timerOptions.Summary)
	require.NotNil(t, env.fireTimer)

	return wp, env, codec
}

func runTaskExpectFlush(t *testing.T, wp *Workflow, codec *recordingCodec) []*internal.Message {
	t.Helper()
	codec.called = false
	codec.flushed = nil

	var recovered any
	func() {
		defer func() {
			recovered = recover()
		}()
		wp.OnWorkflowTaskStarted(time.Second)
	}()

	err, ok := recovered.(error)
	require.True(t, ok, "expected flush error panic, got %v", recovered)
	require.True(t, codec.called)
	require.ErrorContains(t, err, codec.flushErr.Error())
	require.Empty(t, wp.callbacks)
	require.False(t, wp.inLoop.Load())

	return codec.flushed
}

func TestLocalActivityBackoffStartsTimerAndRetriesAfterTimer(t *testing.T) {
	wp, env, _ := scheduleLocalActivityBackoff(t, 42, 3, 30*time.Second)
	initialScheduledTime := env.params.ScheduledTime

	env.now = env.now.Add(30 * time.Second)
	env.fireTimer(nil, nil)
	require.Len(t, wp.callbacks, 1)
	require.Equal(t, 1, env.laCalls)

	wp.OnWorkflowTaskStarted(time.Second)

	require.Empty(t, wp.callbacks)
	require.Empty(t, wp.mq.Messages())
	require.False(t, wp.inLoop.Load())
	require.Equal(t, 2, env.laCalls)
	require.Equal(t, int32(4), env.params.Attempt)
	require.Equal(t, initialScheduledTime, env.params.ScheduledTime)

	// Cancel targets the active local activity after the retry starts.
	require.NoError(t, wp.canceller.Cancel(42))
	require.Equal(t, 1, env.laCancelCount)
	require.Equal(t, &bindings.LocalActivityID{}, env.canceledLA)
	require.Zero(t, env.timerCancelCount)
}

func TestLocalActivityBackoffCancelsTimerInline(t *testing.T) {
	wp, env, codec := scheduleLocalActivityBackoff(t, 42, 1, 30*time.Second)
	env.cancelTimerErr = temporal.NewCanceledError()

	wp.pipeline = []*internal.Message{
		{
			ID:      99,
			Command: &internal.Cancel{CommandIDs: []uint64{42}},
		},
	}

	flushed := runTaskExpectFlush(t, wp, codec)

	require.Equal(t, 1, env.timerCancelCount)
	require.Equal(t, &bindings.TimerID{}, env.canceledTimer)
	require.Equal(t, 1, env.laCalls)
	require.Len(t, flushed, 2)
	require.Equal(t, uint64(42), flushed[0].ID)
	require.NotNil(t, flushed[0].Failure)
	require.NotNil(t, flushed[0].Failure.GetCanceledFailureInfo())
	require.Equal(t, uint64(99), flushed[1].ID)
	require.Nil(t, flushed[1].Failure)
	require.NoError(t, wp.canceller.Cancel(42))
	require.Equal(t, 1, env.timerCancelCount)
}

func TestLocalActivityBackoffTimerErrorQueuedWhenOutOfLoop(t *testing.T) {
	wp, env, codec := scheduleLocalActivityBackoff(t, 42, 1, 30*time.Second)

	env.fireTimer(nil, temporal.NewCanceledError())
	require.Len(t, wp.callbacks, 1)
	require.Empty(t, wp.mq.Messages())

	flushed := runTaskExpectFlush(t, wp, codec)

	require.Equal(t, 1, env.laCalls)
	require.Len(t, flushed, 1)
	require.Equal(t, uint64(42), flushed[0].ID)
	require.NotNil(t, flushed[0].Failure)
	require.NotNil(t, flushed[0].Failure.GetCanceledFailureInfo())
	require.NoError(t, wp.canceller.Cancel(42))
	require.Zero(t, env.timerCancelCount)
}

func TestLocalActivityNoBackoffRetryBranches(t *testing.T) {
	cases := []struct {
		name           string
		err            error
		backoff        time.Duration
		expectCanceled bool
		wantMessage    string
	}{
		{
			name:           "canceled error with positive backoff skips timer",
			err:            temporal.NewCanceledError(),
			backoff:        30 * time.Second,
			expectCanceled: true,
		},
		{
			name:        "failure with zero backoff skips timer",
			err:         errors.New("terminal failure"),
			backoff:     0,
			wantMessage: "terminal failure",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wp, env, codec := startLocalActivityWorkflow(t, 42)

			env.laHandler(&bindings.LocalActivityResultWrapper{
				Err:     tc.err,
				Attempt: 1,
				Backoff: tc.backoff,
			})
			require.Len(t, wp.callbacks, 1)

			flushed := runTaskExpectFlush(t, wp, codec)

			require.Zero(t, env.timerCount)
			require.Equal(t, 1, env.laCalls)
			require.Len(t, flushed, 1)
			require.Equal(t, uint64(42), flushed[0].ID)
			require.NotNil(t, flushed[0].Failure)
			if tc.expectCanceled {
				require.NotNil(t, flushed[0].Failure.GetCanceledFailureInfo())
			} else {
				require.Equal(t, tc.wantMessage, flushed[0].Failure.GetMessage())
			}
			require.NoError(t, wp.canceller.Cancel(42))
			require.Zero(t, env.laCancelCount)
		})
	}
}

func TestLocalActivityConsecutiveBackoffRetries(t *testing.T) {
	okPayload, err := converter.GetDefaultDataConverter().ToPayloads("done")
	require.NoError(t, err)

	cases := []struct {
		name        string
		finalResult *bindings.LocalActivityResultWrapper
		wantPayload *commonpb.Payloads
		wantErrMsg  string
	}{
		{
			name: "succeeds on attempt 5",
			finalResult: &bindings.LocalActivityResultWrapper{
				Result: okPayload,
			},
			wantPayload: okPayload,
		},
		{
			name: "fails terminally on attempt 5",
			finalResult: &bindings.LocalActivityResultWrapper{
				Err:     errors.New("exhausted"),
				Attempt: 5,
				Backoff: 0,
			},
			wantErrMsg: "exhausted",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wp, env, codec := startLocalActivityWorkflow(t, 42)
			initialScheduledTime := env.params.ScheduledTime

			// Attempt 1 fails with 15s backoff.
			env.laHandler(&bindings.LocalActivityResultWrapper{
				Err:     errors.New("attempt 1 failed"),
				Attempt: 1,
				Backoff: 15 * time.Second,
			})
			wp.OnWorkflowTaskStarted(time.Second)
			require.Equal(t, 1, env.timerCount)
			require.Equal(t, 15*time.Second, env.timerDuration)
			require.Equal(t, "LocalActivity Backoff", env.timerOptions.Summary)
			require.Empty(t, wp.mq.Messages())

			// Timer 1 fires after 15s and schedules attempt 2.
			env.now = env.now.Add(15 * time.Second)
			env.fireTimer(nil, nil)
			wp.OnWorkflowTaskStarted(time.Second)
			require.Equal(t, 2, env.laCalls)
			require.Equal(t, int32(2), env.params.Attempt)
			require.Equal(t, initialScheduledTime, env.params.ScheduledTime)
			require.Empty(t, wp.mq.Messages())

			// Local retries reach attempt 4 and fail with 30s backoff.
			env.laHandler(&bindings.LocalActivityResultWrapper{
				Err:     errors.New("attempt 4 failed"),
				Attempt: 4,
				Backoff: 30 * time.Second,
			})
			wp.OnWorkflowTaskStarted(time.Second)
			require.Equal(t, 2, env.timerCount)
			require.Equal(t, 30*time.Second, env.timerDuration)
			require.Equal(t, "LocalActivity Backoff", env.timerOptions.Summary)
			require.Empty(t, wp.mq.Messages())

			// Timer 2 fires after 30s and schedules attempt 5.
			env.now = env.now.Add(30 * time.Second)
			env.fireTimer(nil, nil)
			wp.OnWorkflowTaskStarted(time.Second)
			require.Equal(t, 3, env.laCalls)
			require.Equal(t, int32(5), env.params.Attempt)
			require.Equal(t, initialScheduledTime, env.params.ScheduledTime)
			require.Empty(t, wp.mq.Messages())

			// Attempt 5 completes with the final outcome.
			env.laHandler(tc.finalResult)
			flushed := runTaskExpectFlush(t, wp, codec)

			require.Equal(t, 2, env.timerCount)
			require.Equal(t, 3, env.laCalls)
			require.Len(t, flushed, 1)
			require.Equal(t, uint64(42), flushed[0].ID)
			if tc.wantErrMsg != "" {
				require.NotNil(t, flushed[0].Failure)
				require.Equal(t, tc.wantErrMsg, flushed[0].Failure.GetMessage())
			} else {
				require.Nil(t, flushed[0].Failure)
				require.Equal(t, tc.wantPayload, flushed[0].Payloads)
			}
		})
	}
}

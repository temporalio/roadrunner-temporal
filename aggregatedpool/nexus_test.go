package aggregatedpool

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	protocolV1 "github.com/roadrunner-server/api-go/v6/temporal/v1"
	"github.com/roadrunner-server/pool/v2/payload"
	staticPool "github.com/roadrunner-server/pool/v2/pool/static_pool"
	"github.com/roadrunner-server/pool/v2/worker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/temporalio/roadrunner-temporal/v6/api"
	"github.com/temporalio/roadrunner-temporal/v6/canceller"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	rrproto "github.com/temporalio/roadrunner-temporal/v6/internal/codec/proto"
	"github.com/temporalio/roadrunner-temporal/v6/queue"
	"github.com/temporalio/roadrunner-temporal/v6/registry"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	"go.temporal.io/sdk/converter"
	bindings "go.temporal.io/sdk/internalbindings"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	pb "google.golang.org/protobuf/proto"

	"github.com/nexus-rpc/sdk-go/nexus"
)

func handlerFailure(message, errType string, retry enumspb.NexusHandlerErrorRetryBehavior, cause *failurepb.Failure) *failurepb.Failure {
	return &failurepb.Failure{
		Message:    message,
		StackTrace: "Handler.php:42",
		Cause:      cause,
		FailureInfo: &failurepb.Failure_NexusHandlerFailureInfo{
			NexusHandlerFailureInfo: &failurepb.NexusHandlerFailureInfo{
				Type:          errType,
				RetryBehavior: retry,
			},
		},
	}
}

func applicationFailure(message, errType string, nonRetryable bool, cause *failurepb.Failure) *failurepb.Failure {
	return &failurepb.Failure{
		Message: message,
		Cause:   cause,
		FailureInfo: &failurepb.Failure_ApplicationFailureInfo{
			ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{
				Type:         errType,
				NonRetryable: nonRetryable,
			},
		},
	}
}

func TestNexusErrorFromFailure_HandlerErrors(t *testing.T) {
	innerCause := applicationFailure("missing field", "InvalidArgument", true, nil)

	cases := []struct {
		name           string
		input          *failurepb.Failure
		typ            nexus.HandlerErrorType
		retry          nexus.HandlerErrorRetryBehavior
		retryProto     enumspb.NexusHandlerErrorRetryBehavior
		wantCauseType  string
		wantCauseError string
	}{
		{
			name:       "non retryable bad request without cause",
			input:      handlerFailure("payload parsing failed", "BAD_REQUEST", enumspb.NEXUS_HANDLER_ERROR_RETRY_BEHAVIOR_NON_RETRYABLE, nil),
			typ:        nexus.HandlerErrorTypeBadRequest,
			retry:      nexus.HandlerErrorRetryBehaviorNonRetryable,
			retryProto: enumspb.NEXUS_HANDLER_ERROR_RETRY_BEHAVIOR_NON_RETRYABLE,
		},
		{
			name:           "non retryable bad request with application cause",
			input:          handlerFailure("payload parsing failed", "BAD_REQUEST", enumspb.NEXUS_HANDLER_ERROR_RETRY_BEHAVIOR_NON_RETRYABLE, innerCause),
			typ:            nexus.HandlerErrorTypeBadRequest,
			retry:          nexus.HandlerErrorRetryBehaviorNonRetryable,
			retryProto:     enumspb.NEXUS_HANDLER_ERROR_RETRY_BEHAVIOR_NON_RETRYABLE,
			wantCauseType:  "InvalidArgument",
			wantCauseError: "missing field",
		},
		{
			name:       "retryable internal",
			input:      handlerFailure("try again", "INTERNAL", enumspb.NEXUS_HANDLER_ERROR_RETRY_BEHAVIOR_RETRYABLE, nil),
			typ:        nexus.HandlerErrorTypeInternal,
			retry:      nexus.HandlerErrorRetryBehaviorRetryable,
			retryProto: enumspb.NEXUS_HANDLER_ERROR_RETRY_BEHAVIOR_RETRYABLE,
		},
		{
			name:       "unspecified retry behavior",
			input:      handlerFailure("unavailable", "UNAVAILABLE", enumspb.NEXUS_HANDLER_ERROR_RETRY_BEHAVIOR_UNSPECIFIED, nil),
			typ:        nexus.HandlerErrorTypeUnavailable,
			retry:      nexus.HandlerErrorRetryBehaviorUnspecified,
			retryProto: enumspb.NEXUS_HANDLER_ERROR_RETRY_BEHAVIOR_UNSPECIFIED,
		},
	}

	fc := temporal.GetDefaultFailureConverter()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := nexusErrorFromFailure(tc.input)

			he, ok := errors.AsType[*nexus.HandlerError](err)
			require.True(t, ok, "expected *nexus.HandlerError, got %T", err)
			assert.Equal(t, tc.typ, he.Type)
			assert.Equal(t, tc.retry, he.RetryBehavior)
			assert.Equal(t, tc.input.GetMessage(), he.Message)
			assert.Equal(t, tc.input.GetStackTrace(), he.StackTrace)

			_, nestedHandlerErr := errors.AsType[*nexus.HandlerError](he.Cause)
			assert.False(t, nestedHandlerErr, "handler error must not wrap another HandlerError")

			roundTripped := fc.ErrorToFailure(err)
			require.NotNil(t, roundTripped.GetNexusHandlerFailureInfo())
			assert.Equal(t, string(tc.typ), roundTripped.GetNexusHandlerFailureInfo().GetType())
			assert.Equal(t, tc.retryProto, roundTripped.GetNexusHandlerFailureInfo().GetRetryBehavior())
			assert.Equal(t, tc.input.GetMessage(), roundTripped.GetMessage())

			if tc.wantCauseType == "" {
				assert.NoError(t, he.Cause)
				assert.Nil(t, roundTripped.GetCause())
				return
			}

			appErr, ok := errors.AsType[*temporal.ApplicationError](he.Cause)
			require.True(t, ok)
			assert.Equal(t, tc.wantCauseType, appErr.Type())
			assert.Equal(t, tc.wantCauseError, appErr.Message())
			require.NotNil(t, roundTripped.GetCause())
			assert.Nil(t, roundTripped.GetCause().GetNexusHandlerFailureInfo())
			assert.Equal(t, tc.wantCauseType, roundTripped.GetCause().GetApplicationFailureInfo().GetType())
		})
	}
}

func TestNexusErrorFromFailure_OperationErrors(t *testing.T) {
	innerCause := applicationFailure("account locked", "DomainError", true, nil)

	cases := []struct {
		name           string
		input          *failurepb.Failure
		state          nexus.OperationState
		wantCauseType  string
		wantCauseError string
	}{
		{
			name:  "canceled without cause",
			input: &failurepb.Failure{Message: "canceled", FailureInfo: &failurepb.Failure_CanceledFailureInfo{CanceledFailureInfo: &failurepb.CanceledFailureInfo{}}},
			state: nexus.OperationStateCanceled,
		},
		{
			name:           "canceled with cause",
			input:          &failurepb.Failure{Message: "canceled", Cause: innerCause, FailureInfo: &failurepb.Failure_CanceledFailureInfo{CanceledFailureInfo: &failurepb.CanceledFailureInfo{}}},
			state:          nexus.OperationStateCanceled,
			wantCauseType:  "DomainError",
			wantCauseError: "account locked",
		},
		{
			name:  "failed operation error without cause",
			input: applicationFailure("deliberate failure", nexusOperationErrorType, true, nil),
			state: nexus.OperationStateFailed,
		},
		{
			name:           "failed operation error with cause",
			input:          applicationFailure("deliberate failure", nexusOperationErrorType, true, innerCause),
			state:          nexus.OperationStateFailed,
			wantCauseType:  "DomainError",
			wantCauseError: "account locked",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := nexusErrorFromFailure(tc.input)

			oe, ok := errors.AsType[*nexus.OperationError](err)
			require.True(t, ok, "expected *nexus.OperationError, got %T", err)
			assert.Equal(t, tc.state, oe.State)
			assert.Equal(t, tc.input.GetMessage(), oe.Message)

			if tc.wantCauseType == "" {
				assert.NoError(t, oe.Cause, "operation error without inner cause must not wrap itself")
				return
			}

			_, nestedCanceled := errors.AsType[*temporal.CanceledError](oe.Cause)
			assert.False(t, nestedCanceled, "canceled operation error must not wrap another CanceledError")
			appErr, ok := errors.AsType[*temporal.ApplicationError](oe.Cause)
			require.True(t, ok)
			assert.Equal(t, tc.wantCauseType, appErr.Type())
			assert.Equal(t, tc.wantCauseError, appErr.Message())
		})
	}
}

func TestNexusErrorFromFailure_NonNexusFailuresPassThrough(t *testing.T) {
	cases := []struct {
		name             string
		input            *failurepb.Failure
		wantType         string
		wantNonRetryable bool
	}{
		{
			name:             "non-retryable application failure preserves non-retryable flag",
			input:            applicationFailure("bad state", "DomainException", true, nil),
			wantType:         "DomainException",
			wantNonRetryable: true,
		},
		{
			name:             "retryable application failure",
			input:            applicationFailure("boom", "RuntimeException", false, nil),
			wantType:         "RuntimeException",
			wantNonRetryable: false,
		},
		{
			name:             "failure without failure info",
			input:            &failurepb.Failure{Message: "nothing to go on"},
			wantType:         "",
			wantNonRetryable: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := nexusErrorFromFailure(tc.input)

			_, isHandler := errors.AsType[*nexus.HandlerError](err)
			assert.False(t, isHandler)
			_, isOp := errors.AsType[*nexus.OperationError](err)
			assert.False(t, isOp)

			appErr, ok := errors.AsType[*temporal.ApplicationError](err)
			require.True(t, ok, "expected *temporal.ApplicationError, got %T", err)
			assert.Equal(t, tc.input.GetMessage(), appErr.Message())
			assert.Equal(t, tc.wantType, appErr.Type())
			assert.Equal(t, tc.wantNonRetryable, appErr.NonRetryable())
		})
	}
}

func TestNexusHandler_DecodeStartReply(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	h := NewNexusHandler(nil, nil, log, "default")

	syncPayload, err := converter.GetDefaultDataConverter().ToPayload("hello")
	require.NoError(t, err)

	cases := []struct {
		name      string
		msg       *internal.Message
		wantAsync bool
		wantToken string
		wantSync  bool
		wantLinks int
		wantErr   bool
	}{
		{
			name: "sync reply with payload and valid link",
			msg: &internal.Message{
				Command: &internal.NexusOperationStarted{
					Async: false,
					Links: []internal.NexusLink{
						{URL: "temporal:///namespaces/default/workflows/wf-1/run-1/history", Type: "temporal.api.common.v1.Link.WorkflowEvent"},
						{URL: "", Type: "ignored"},
						{URL: "://bad-url", Type: "ignored"},
					},
				},
				Payloads: &commonpb.Payloads{Payloads: []*commonpb.Payload{syncPayload}},
			},
			wantSync:  true,
			wantLinks: 1,
		},
		{
			name: "sync reply with nil payload",
			msg: &internal.Message{
				Command: &internal.NexusOperationStarted{Async: false},
			},
			wantSync: true,
		},
		{
			name: "async reply with token",
			msg: &internal.Message{
				Command: &internal.NexusOperationStarted{Async: true, Token: "tok-123"},
			},
			wantAsync: true,
			wantToken: "tok-123",
		},
		{
			name:    "empty reply returns non-retryable handler error",
			msg:     &internal.Message{},
			wantErr: true,
		},
		{
			name:    "unexpected command returns non-retryable handler error",
			msg:     &internal.Message{Command: &internal.CompleteWorkflow{}},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := nexus.WithHandlerContext(t.Context(), nexus.HandlerInfo{
				Service:   "GreetingService",
				Operation: "greet",
			})

			res, err := h.decodeStartReply(ctx, tc.msg)
			if tc.wantErr {
				he, ok := errors.AsType[*nexus.HandlerError](err)
				require.True(t, ok, "expected *nexus.HandlerError, got %T", err)
				assert.Equal(t, nexus.HandlerErrorTypeInternal, he.Type)
				assert.Equal(t, nexus.HandlerErrorRetryBehaviorNonRetryable, he.RetryBehavior)
				return
			}

			require.NoError(t, err)
			assert.Len(t, nexus.HandlerLinks(ctx), tc.wantLinks)

			if tc.wantAsync {
				asyncRes, ok := res.(*nexus.HandlerStartOperationResultAsync)
				require.True(t, ok)
				assert.Equal(t, tc.wantToken, asyncRes.OperationToken)
				return
			}

			if tc.wantSync {
				syncRes, ok := res.(*nexus.HandlerStartOperationResultSync[converter.RawValue])
				require.True(t, ok)
				if tc.msg.Payloads != nil {
					assert.Equal(t, syncPayload, syncRes.Value.Payload())
				} else {
					assert.Nil(t, syncRes.Value.Payload())
				}
			}
		})
	}
}

type cancelRecordingPool struct {
	api.Pool

	mu           sync.Mutex
	calls        [][]byte
	firstStarted chan struct{}
	secondCall   chan struct{}
}

func (p *cancelRecordingPool) Exec(ctx context.Context, pld *payload.Payload, _ chan struct{}) (chan *staticPool.PExec, error) {
	bodyCopy := bytes.Clone(pld.Body)

	p.mu.Lock()
	p.calls = append(p.calls, bodyCopy)
	callNum := len(p.calls)
	p.mu.Unlock()

	if callNum == 1 {
		close(p.firstStarted)
		<-ctx.Done()
		select {
		case <-p.secondCall:
		case <-time.After(50 * time.Millisecond):
		}
		return nil, ctx.Err()
	}

	select {
	case p.secondCall <- struct{}{}:
	default:
	}
	return nil, errors.New("unexpected secondary pool call")
}

func TestNexusStartOperation_ContextCancelDoesNotSendMethodCancel(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	codec := rrproto.NewCodec(log, converter.GetDefaultDataConverter())
	pool := &cancelRecordingPool{
		firstStarted: make(chan struct{}),
		secondCall:   make(chan struct{}, 1),
	}
	h := NewNexusHandler(codec, pool, log, "default")

	op := &nexusOperation{
		name:        "greet",
		serviceName: "GreetingService",
		taskQueue:   "nexus-tq",
		handler:     h,
	}

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-pool.firstStarted
		cancel()
	}()

	_, err := op.Start(ctx, converter.NewRawValue(nil), nexus.StartOperationOptions{
		RequestID: "req-1",
		Header:    nexus.Header{"request-timeout": "10s"},
	})
	require.Error(t, err)

	pool.mu.Lock()
	calls := slices.Clone(pool.calls)
	pool.mu.Unlock()

	require.Len(t, calls, 1, "context cancellation must not dispatch CancelNexusOperationMethod to the pool")

	var frame protocolV1.Frame
	require.NoError(t, pb.Unmarshal(calls[0], &frame))
	require.Len(t, frame.Messages, 1)
	assert.Equal(t, "InvokeNexusOperation", frame.Messages[0].GetCommand())
	assert.NotContains(t, string(frame.Messages[0].GetOptions()), "invocationId")
	assert.Contains(t, string(frame.Messages[0].GetOptions()), `"request-timeout":"10s"`)

	_, initErr := internal.InitCommand("CancelNexusOperationMethod")
	require.Error(t, initErr)
}

type stubWorkerPool struct {
	api.Pool
}

func (stubWorkerPool) Workers() []*worker.Process { return nil }

type stubNexusWorkflowEnv struct {
	bindings.WorkflowEnvironment

	executeFn    func(params bindings.ExecuteNexusOperationParams, cb func(*commonpb.Payload, error), started func(string, error)) int64
	canceledSeqs []int64
	abandonedSeq []int64
}

func (e *stubNexusWorkflowEnv) GetDataConverter() converter.DataConverter {
	return converter.GetDefaultDataConverter()
}

func (e *stubNexusWorkflowEnv) GetFailureConverter() converter.FailureConverter {
	return temporal.GetDefaultFailureConverter()
}

func (e *stubNexusWorkflowEnv) ExecuteNexusOperation(
	params bindings.ExecuteNexusOperationParams,
	callback func(*commonpb.Payload, error),
	startedHandler func(token string, e error),
) int64 {
	return e.executeFn(params, callback, startedHandler)
}

func (e *stubNexusWorkflowEnv) RequestCancelNexusOperation(seq int64) {
	e.canceledSeqs = append(e.canceledSeqs, seq)
}

func (e *stubNexusWorkflowEnv) AbandonNexusOperation(seq int64) {
	e.abandonedSeq = append(e.abandonedSeq, seq)
}

func newTestNexusWorkflow(env bindings.WorkflowEnvironment) *Workflow {
	wp := &Workflow{
		env:             env,
		pool:            stubWorkerPool{},
		mq:              queue.NewMessageQueue(seq),
		canceller:       new(canceller.Canceller),
		nexusStarted:    new(registry.NexusStartedRegistry),
		nexusAbandonOps: make(map[uint64]struct{}),
		log:             slog.New(slog.DiscardHandler),
	}
	wp.inLoop.Store(true)
	return wp
}

func TestWorkflow_ExecuteNexusOperation_InlineFailureDoesNotRegisterCancellerOrHangStart(t *testing.T) {
	inlineErr := errors.New("summary encode failed")
	env := &stubNexusWorkflowEnv{
		executeFn: func(_ bindings.ExecuteNexusOperationParams, cb func(*commonpb.Payload, error), _ func(string, error)) int64 {
			cb(nil, inlineErr)
			return 0
		},
	}
	wp := newTestNexusWorkflow(env)

	err := wp.handleMessage(&internal.Message{
		ID: 10,
		Command: &internal.ExecuteNexusOperation{
			Endpoint:  "ep",
			Service:   "GreetingService",
			Operation: "greet",
		},
	})
	require.NoError(t, err)

	// Cancel must skip RequestCancelNexusOperation(0) after an inline failure.
	require.NoError(t, wp.canceller.Cancel(10))
	assert.Empty(t, env.canceledSeqs)
	assert.Empty(t, env.abandonedSeq)

	// GetNexusOperationStarted must return the inline error immediately.
	err = wp.handleMessage(&internal.Message{
		ID:      11,
		Command: &internal.GetNexusOperationStarted{ID: 10},
	})
	require.NoError(t, err)

	msgs := wp.mq.Messages()
	require.Len(t, msgs, 2)
	assert.Equal(t, uint64(10), msgs[0].ID)
	require.NotNil(t, msgs[0].Failure)
	assert.Contains(t, msgs[0].Failure.GetMessage(), inlineErr.Error())
	assert.Equal(t, uint64(11), msgs[1].ID)
	require.NotNil(t, msgs[1].Failure)
	assert.Contains(t, msgs[1].Failure.GetMessage(), inlineErr.Error())
}

func TestWorkflow_ExecuteNexusOperation_InvalidEndpointOrServiceReturnsError(t *testing.T) {
	cases := []struct {
		name     string
		endpoint string
		service  string
	}{
		{name: "empty endpoint", endpoint: "", service: "GreetingService"},
		{name: "empty service", endpoint: "ep", service: ""},
		{name: "reserved endpoint prefix", endpoint: "__temporal_ep", service: "GreetingService"},
		{name: "reserved service prefix", endpoint: "ep", service: "__temporal_svc"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := &stubNexusWorkflowEnv{
				executeFn: func(_ bindings.ExecuteNexusOperationParams, _ func(*commonpb.Payload, error), _ func(string, error)) int64 {
					t.Fatal("ExecuteNexusOperation must not be called for invalid endpoint/service")
					return 0
				},
			}
			wp := newTestNexusWorkflow(env)

			err := wp.handleMessage(&internal.Message{
				ID: 1,
				Command: &internal.ExecuteNexusOperation{
					Endpoint:  tc.endpoint,
					Service:   tc.service,
					Operation: "greet",
				},
			})
			require.Error(t, err)
		})
	}
}

func TestWorkflow_ExecuteNexusOperation_CancellationType(t *testing.T) {
	cases := []struct {
		name          string
		cancelType    workflow.NexusOperationCancellationType
		wantCanceled  []int64
		wantAbandoned []int64
	}{
		{
			name:          "abandon calls AbandonNexusOperation",
			cancelType:    workflow.NexusOperationCancellationTypeAbandon,
			wantAbandoned: []int64{42},
		},
		{
			name:         "try cancel calls RequestCancelNexusOperation",
			cancelType:   workflow.NexusOperationCancellationTypeTryCancel,
			wantCanceled: []int64{42},
		},
		{
			name:         "wait completed calls RequestCancelNexusOperation",
			cancelType:   workflow.NexusOperationCancellationTypeWaitCompleted,
			wantCanceled: []int64{42},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := &stubNexusWorkflowEnv{
				executeFn: func(_ bindings.ExecuteNexusOperationParams, _ func(*commonpb.Payload, error), _ func(string, error)) int64 {
					return 42
				},
			}
			wp := newTestNexusWorkflow(env)

			require.NoError(t, wp.handleMessage(&internal.Message{
				ID: 20,
				Command: &internal.ExecuteNexusOperation{
					Endpoint:  "ep",
					Service:   "GreetingService",
					Operation: "waitForCancel",
					Options:   internal.NexusOperationOptions{CancellationType: int(tc.cancelType)},
				},
			}))

			require.NoError(t, wp.canceller.Cancel(20))
			assert.Equal(t, tc.wantCanceled, env.canceledSeqs)
			assert.Equal(t, tc.wantAbandoned, env.abandonedSeq)
		})
	}
}

func TestWorkflow_ExecuteNexusOperation_StartEnvelopeAndCompletionPayloads(t *testing.T) {
	resultPayload, err := converter.GetDefaultDataConverter().ToPayload("hello")
	require.NoError(t, err)

	cases := []struct {
		name           string
		token          string
		result         *commonpb.Payload
		wantAsync      bool
		wantToken      string
		wantPayloadCnt int
	}{
		{
			name:           "async start with non-nil result payload",
			token:          "tok-1",
			result:         resultPayload,
			wantAsync:      true,
			wantToken:      "tok-1",
			wantPayloadCnt: 1,
		},
		{
			name:           "sync start with nil result payload",
			token:          "",
			result:         nil,
			wantAsync:      false,
			wantToken:      "",
			wantPayloadCnt: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotComplete func(*commonpb.Payload, error)
			var gotStarted func(string, error)
			env := &stubNexusWorkflowEnv{
				executeFn: func(_ bindings.ExecuteNexusOperationParams, cb func(*commonpb.Payload, error), started func(string, error)) int64 {
					gotComplete = cb
					gotStarted = started
					return 7
				},
			}
			wp := newTestNexusWorkflow(env)

			require.NoError(t, wp.handleMessage(&internal.Message{
				ID: 30,
				Command: &internal.ExecuteNexusOperation{
					Endpoint:  "ep",
					Service:   "GreetingService",
					Operation: "greet",
				},
			}))

			// Deliver the start callback before GetNexusOperationStarted arrives.
			gotStarted(tc.token, nil)
			wp.pendingFlush = false

			require.NoError(t, wp.handleMessage(&internal.Message{
				ID:      31,
				Command: &internal.GetNexusOperationStarted{ID: 30},
			}))
			assert.True(t, wp.pendingFlush)

			gotComplete(tc.result, nil)

			msgs := wp.mq.Messages()
			require.Len(t, msgs, 2)
			assert.Equal(t, uint64(31), msgs[0].ID)

			var envelope internal.NexusStartEnvelope
			require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(msgs[0].Payloads, &envelope))
			assert.Equal(t, tc.wantAsync, envelope.Async)
			assert.Equal(t, tc.wantToken, envelope.Token)

			assert.Equal(t, uint64(30), msgs[1].ID)
			assert.Len(t, msgs[1].Payloads.GetPayloads(), tc.wantPayloadCnt)
		})
	}
}

func TestWorkflow_ExecuteNexusOperation_AbandonCancelResolvesStartedWithoutCompletingStartID(t *testing.T) {
	cases := []struct {
		name      string
		cancelIDs []uint64
	}{
		{name: "start then getStarted", cancelIDs: []uint64{40, 41}},
		{name: "getStarted then start", cancelIDs: []uint64{41, 40}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := &stubNexusWorkflowEnv{
				executeFn: func(_ bindings.ExecuteNexusOperationParams, _ func(*commonpb.Payload, error), _ func(string, error)) int64 {
					return 55
				},
			}
			wp := newTestNexusWorkflow(env)

			require.NoError(t, wp.handleMessage(&internal.Message{
				ID: 40,
				Command: &internal.ExecuteNexusOperation{
					Endpoint:  "ep",
					Service:   "GreetingService",
					Operation: "slowOp",
					Options:   internal.NexusOperationOptions{CancellationType: int(workflow.NexusOperationCancellationTypeAbandon)},
				},
			}))
			require.NoError(t, wp.handleMessage(&internal.Message{
				ID:      41,
				Command: &internal.GetNexusOperationStarted{ID: 40},
			}))

			// PHP Scope::cancel() sends Cancel([40]) and Cancel([41]) on Abandon while rejecting 40 locally.
			require.NoError(t, wp.canceller.Cancel(tc.cancelIDs...))
			assert.Equal(t, []int64{55}, env.abandonedSeq)

			msgs := wp.mq.Messages()
			require.Len(t, msgs, 1, "Abandon must resolve GetNexusOperationStarted (41) and NOT push a response for ExecuteNexusOperation (40)")
			assert.Equal(t, uint64(41), msgs[0].ID)
			require.NotNil(t, msgs[0].Failure)
			assert.NotNil(t, msgs[0].Failure.GetCanceledFailureInfo())
		})
	}
}

func TestWorkflow_ExecuteNexusOperation_SyncCompletionOutsideLoopDeliversStarted(t *testing.T) {
	resultPayload, err := converter.GetDefaultDataConverter().ToPayload("sync-ok")
	require.NoError(t, err)

	var gotComplete func(*commonpb.Payload, error)
	var gotStarted func(string, error)
	env := &stubNexusWorkflowEnv{
		executeFn: func(_ bindings.ExecuteNexusOperationParams, cb func(*commonpb.Payload, error), started func(string, error)) int64 {
			gotComplete = cb
			gotStarted = started
			return 77
		},
	}
	wp := newTestNexusWorkflow(env)

	require.NoError(t, wp.handleMessage(&internal.Message{
		ID: 70,
		Command: &internal.ExecuteNexusOperation{
			Endpoint:  "ep",
			Service:   "GreetingService",
			Operation: "greet",
		},
	}))
	require.NoError(t, wp.handleMessage(&internal.Message{
		ID:      71,
		Command: &internal.GetNexusOperationStarted{ID: 70},
	}))

	// Simulate ProcessEvent running between workflow tasks when wp.inLoop is false.
	wp.inLoop.Store(false)
	gotStarted("", nil)
	gotComplete(resultPayload, nil)

	// Drain queued callbacks as OnWorkflowTaskStarted does.
	wp.inLoop.Store(true)
	for i := 0; i < len(wp.callbacks); i++ {
		wp.callbacks[i]()
	}
	wp.callbacks = nil

	msgs := wp.mq.Messages()
	require.Len(t, msgs, 2, "sync Nexus completion outside loop must deliver both GetNexusOperationStarted and ExecuteNexusOperation responses")
	assert.Equal(t, uint64(71), msgs[0].ID)
	assert.Equal(t, uint64(70), msgs[1].ID)

	var envelope internal.NexusStartEnvelope
	require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(msgs[0].Payloads, &envelope))
	assert.False(t, envelope.Async)
	assert.Empty(t, envelope.Token)
}

func TestWorkflow_ExecuteNexusOperation_WaitCompletedCancelDoesNotPrematurelyResolveStarted(t *testing.T) {
	env := &stubNexusWorkflowEnv{
		executeFn: func(_ bindings.ExecuteNexusOperationParams, _ func(*commonpb.Payload, error), _ func(string, error)) int64 {
			return 66
		},
	}
	wp := newTestNexusWorkflow(env)

	require.NoError(t, wp.handleMessage(&internal.Message{
		ID: 50,
		Command: &internal.ExecuteNexusOperation{
			Endpoint:  "ep",
			Service:   "GreetingService",
			Operation: "slowOp",
			Options:   internal.NexusOperationOptions{CancellationType: int(workflow.NexusOperationCancellationTypeWaitCompleted)},
		},
	}))
	require.NoError(t, wp.handleMessage(&internal.Message{
		ID:      51,
		Command: &internal.GetNexusOperationStarted{ID: 50},
	}))

	// Cancel([50, 51]) on WaitCompleted must request cancellation and wait for SDK lifecycle callbacks.
	require.NoError(t, wp.canceller.Cancel(50, 51))
	assert.Equal(t, []int64{66}, env.canceledSeqs)
	assert.Empty(t, wp.mq.Messages(), "WaitCompleted must not prematurely reject GetNexusOperationStarted")
}

// TestNexusHandler_EndpointAndMetricsRecorded verifies B31 and B17 through Temporal's Nexus middleware.
func TestNexusHandler_EndpointAndMetricsRecorded(t *testing.T) {
	var captured [][]byte
	var mu sync.Mutex
	replyBytes := marshalProtoFrame(t, &protocolV1.Message{
		Id:      1,
		Command: "NexusOperationStarted",
		Options: []byte(`{"async":false}`),
	})
	pool := newTestStaticPool(t, func(reqBody []byte) ([]byte, byte) {
		mu.Lock()
		captured = append(captured, bytes.Clone(reqBody))
		mu.Unlock()
		return replyBytes, 0
	})

	log := slog.New(slog.DiscardHandler)
	codec := rrproto.NewCodec(log, converter.GetDefaultDataConverter())
	h := NewNexusHandler(codec, pool, log, "default")
	svc, err := h.CreateNexusService("nexus-tq", "GreetingService", []string{"greet"})
	require.NoError(t, err)

	var s testsuite.WorkflowTestSuite
	mh := &countingMetricsHandler{}
	s.SetMetricsHandler(mh)
	env := s.NewTestWorkflowEnvironment()
	env.RegisterNexusService(svc)

	callerWf := func(ctx workflow.Context) error {
		c := workflow.NewNexusClient("my-endpoint", "GreetingService")
		return c.ExecuteOperation(ctx, "greet", "hi", workflow.NexusOperationOptions{}).Get(ctx, nil)
	}
	env.ExecuteWorkflow(callerWf)
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	mu.Lock()
	require.Len(t, captured, 1)
	raw := captured[0]
	mu.Unlock()

	var fr protocolV1.Frame
	require.NoError(t, pb.Unmarshal(raw, &fr))
	require.Len(t, fr.Messages, 1)
	assert.Contains(t, string(fr.Messages[0].GetOptions()), `"endpoint":"my-endpoint"`, "InvokeNexusOperation must include endpoint from temporalnexus.GetOperationInfo")
	assert.NotEmpty(t, mh.values(RrMetricName), "NexusHandler.roundTrip must update RrMetricName gauge")

	// Also verify CancelNexusOperation populates endpoint and records RrMetricName.
	var cancelCaptured [][]byte
	cancelDone := make(chan struct{})
	cancelReply := marshalProtoFrame(t, &protocolV1.Message{Id: 2})
	asyncReply := marshalProtoFrame(t, &protocolV1.Message{
		Id:      1,
		Command: "NexusOperationStarted",
		Options: []byte(`{"async":true,"token":"tok-async"}`),
	})
	cancelPool := newTestStaticPool(t, func(reqBody []byte) ([]byte, byte) {
		mu.Lock()
		cancelCaptured = append(cancelCaptured, bytes.Clone(reqBody))
		n := len(cancelCaptured)
		mu.Unlock()
		if n == 1 {
			return asyncReply, 0
		}
		if n == 2 {
			close(cancelDone)
		}
		return cancelReply, 0
	})
	cancelH := NewNexusHandler(codec, cancelPool, log, "default")
	cancelSvc, err := cancelH.CreateNexusService("nexus-tq", "CancelService", []string{"waitOp"})
	require.NoError(t, err)

	var s2 testsuite.WorkflowTestSuite
	mh2 := &countingMetricsHandler{}
	s2.SetMetricsHandler(mh2)
	env2 := s2.NewTestWorkflowEnvironment()
	env2.RegisterNexusService(cancelSvc)
	env2.ExecuteWorkflow(func(ctx workflow.Context) error {
		c := workflow.NewNexusClient("cancel-endpoint", "CancelService")
		opCtx, cancel := workflow.WithCancel(ctx)
		fut := c.ExecuteOperation(opCtx, "waitOp", "hi", workflow.NexusOperationOptions{
			CancellationType: workflow.NexusOperationCancellationTypeTryCancel,
		})
		if err := fut.GetNexusOperationExecution().Get(ctx, nil); err != nil {
			return err
		}
		cancel()
		return nil
	})
	require.True(t, env2.IsWorkflowCompleted())
	require.NoError(t, env2.GetWorkflowError())
	select {
	case <-cancelDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for CancelNexusOperation")
	}

	mu.Lock()
	require.Len(t, cancelCaptured, 2)
	cancelRaw := cancelCaptured[1]
	mu.Unlock()

	var cancelFrame protocolV1.Frame
	require.NoError(t, pb.Unmarshal(cancelRaw, &cancelFrame))
	require.Len(t, cancelFrame.Messages, 1)
	assert.Equal(t, "CancelNexusOperation", cancelFrame.Messages[0].GetCommand())
	assert.Contains(t, string(cancelFrame.Messages[0].GetOptions()), `"endpoint":"cancel-endpoint"`)
	assert.NotEmpty(t, mh2.values(RrMetricName))
}

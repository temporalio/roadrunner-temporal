package aggregatedpool

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	protocolV1 "github.com/roadrunner-server/api-go/v6/temporal/v1"
	"github.com/roadrunner-server/pool/v2/payload"
	staticPool "github.com/roadrunner-server/pool/v2/pool/static_pool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/temporalio/roadrunner-temporal/v6/api"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	rrproto "github.com/temporalio/roadrunner-temporal/v6/internal/codec/proto"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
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
	calls := append([][]byte(nil), pool.calls...)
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

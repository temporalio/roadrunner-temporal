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
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	"go.temporal.io/sdk/converter"
	pb "google.golang.org/protobuf/proto"

	"github.com/nexus-rpc/sdk-go/nexus"
)

func handlerFailure(message, errType string, retry enumspb.NexusHandlerErrorRetryBehavior) *failurepb.Failure {
	return &failurepb.Failure{
		Message: message,
		FailureInfo: &failurepb.Failure_NexusHandlerFailureInfo{
			NexusHandlerFailureInfo: &failurepb.NexusHandlerFailureInfo{
				Type:          errType,
				RetryBehavior: retry,
			},
		},
	}
}

func applicationFailure(message, errType string) *failurepb.Failure {
	return &failurepb.Failure{
		Message: message,
		FailureInfo: &failurepb.Failure_ApplicationFailureInfo{
			ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{Type: errType},
		},
	}
}

func TestNexusErrorFromFailure_HandlerErrors(t *testing.T) {
	cases := []struct {
		name  string
		input *failurepb.Failure
		typ   nexus.HandlerErrorType
		retry nexus.HandlerErrorRetryBehavior
	}{
		{
			name:  "non retryable bad request",
			input: handlerFailure("payload parsing failed", "BAD_REQUEST", enumspb.NEXUS_HANDLER_ERROR_RETRY_BEHAVIOR_NON_RETRYABLE),
			typ:   nexus.HandlerErrorTypeBadRequest,
			retry: nexus.HandlerErrorRetryBehaviorNonRetryable,
		},
		{
			name:  "retryable internal",
			input: handlerFailure("try again", "INTERNAL", enumspb.NEXUS_HANDLER_ERROR_RETRY_BEHAVIOR_RETRYABLE),
			typ:   nexus.HandlerErrorTypeInternal,
			retry: nexus.HandlerErrorRetryBehaviorRetryable,
		},
		{
			name:  "unspecified retry behavior",
			input: handlerFailure("unavailable", "UNAVAILABLE", enumspb.NEXUS_HANDLER_ERROR_RETRY_BEHAVIOR_UNSPECIFIED),
			typ:   nexus.HandlerErrorTypeUnavailable,
			retry: nexus.HandlerErrorRetryBehaviorUnspecified,
		},
		{
			name:  "application failure without a nexus type",
			input: applicationFailure("boom", "RuntimeException"),
			typ:   nexus.HandlerErrorTypeInternal,
			retry: nexus.HandlerErrorRetryBehaviorUnspecified,
		},
		{
			name:  "failure without failure info",
			input: &failurepb.Failure{Message: "nothing to go on"},
			typ:   nexus.HandlerErrorTypeInternal,
			retry: nexus.HandlerErrorRetryBehaviorUnspecified,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var he *nexus.HandlerError
			require.ErrorAs(t, nexusErrorFromFailure(tc.input), &he)
			assert.Equal(t, tc.typ, he.Type)
			assert.Equal(t, tc.retry, he.RetryBehavior)
			assert.Equal(t, tc.input.GetMessage(), he.Message)
			assert.ErrorContains(t, he.Cause, tc.input.GetMessage())
		})
	}
}

func TestNexusErrorFromFailure_OperationErrors(t *testing.T) {
	cases := []struct {
		name  string
		input *failurepb.Failure
		state nexus.OperationState
	}{
		{
			name:  "canceled failure info",
			input: &failurepb.Failure{Message: "canceled", FailureInfo: &failurepb.Failure_CanceledFailureInfo{CanceledFailureInfo: &failurepb.CanceledFailureInfo{}}},
			state: nexus.OperationStateCanceled,
		},
		{
			name:  "operation error type",
			input: applicationFailure("deliberate failure", nexusOperationErrorType),
			state: nexus.OperationStateFailed,
		},
		{
			name:  "legacy prefixed failed state",
			input: applicationFailure("deliberate failure", nexusOperationErrorTypePrefix+"failed"),
			state: nexus.OperationStateFailed,
		},
		{
			name:  "legacy prefixed canceled state",
			input: applicationFailure("stopped", nexusOperationErrorTypePrefix+"canceled"),
			state: nexus.OperationStateCanceled,
		},
		{
			name:  "legacy prefixed unknown state coerces to failed",
			input: applicationFailure("huh", nexusOperationErrorTypePrefix+"running"),
			state: nexus.OperationStateFailed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var oe *nexus.OperationError
			require.ErrorAs(t, nexusErrorFromFailure(tc.input), &oe)
			assert.Equal(t, tc.state, oe.State)
			assert.Equal(t, tc.input.GetMessage(), oe.Message)
			assert.ErrorContains(t, oe.Cause, tc.input.GetMessage())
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

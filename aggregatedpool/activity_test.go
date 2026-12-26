package aggregatedpool

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	protocolV1 "github.com/roadrunner-server/api-go/v6/temporal/v1"
	"github.com/roadrunner-server/pool/v2/payload"
	staticPool "github.com/roadrunner-server/pool/v2/pool/static_pool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/temporalio/roadrunner-temporal/v6/api"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	rrproto "github.com/temporalio/roadrunner-temporal/v6/internal/codec/proto"
	commonpb "go.temporal.io/api/common/v1"
	failurepb "go.temporal.io/api/failure/v1"
	tActivity "go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

type captureEncodeCodec struct {
	api.Codec

	encodeErr error
	encoded   []*internal.Message
}

func (c *captureEncodeCodec) Encode(_ *internal.Context, _ *payload.Payload, msg ...*internal.Message) error {
	c.encoded = append(c.encoded, msg...)
	return c.encodeErr
}

type failingExecPool struct {
	api.Pool

	err error
}

func (p *failingExecPool) QueueSize() uint64 { return 1 }

func (p *failingExecPool) Exec(_ context.Context, _ *payload.Payload, _ chan struct{}) (chan *staticPool.PExec, error) {
	return nil, p.err
}

// TestActivity_ZeroArgRetryWithHeartbeatDetailsDoesNotPanic verifies B3 and B15.
func TestActivity_ZeroArgRetryWithHeartbeatDetailsDoesNotPanic(t *testing.T) {
	var s testsuite.WorkflowTestSuite
	env := s.NewTestActivityEnvironment()

	hbPayload, err := converter.GetDefaultDataConverter().ToPayload("progress-42")
	require.NoError(t, err)
	env.SetHeartbeatDetails(&commonpb.Payloads{Payloads: []*commonpb.Payload{hbPayload}})

	codec := &captureEncodeCodec{encodeErr: errors.New("stop after encode")}
	pool := &failingExecPool{err: errors.New("unused")}
	actDef := NewActivityDefinition(codec, pool, slog.New(slog.DiscardHandler), false)

	env.RegisterActivityWithOptions(actDef.execute, tActivity.RegisterOptions{Name: "ZeroArgAct"})

	// Passing nil Payloads simulates a zero-argument activity invocation.
	_, execErr := env.ExecuteActivity("ZeroArgAct", (*commonpb.Payloads)(nil))
	require.ErrorContains(t, execErr, "stop after encode")

	// B3: msg.Payloads must contain the heartbeat detail payload without nil panic.
	require.Len(t, codec.encoded, 1)
	require.NotNil(t, codec.encoded[0].Payloads)
	require.Len(t, codec.encoded[0].Payloads.Payloads, 1)
	require.Equal(t, hbPayload, codec.encoded[0].Payloads.Payloads[0])

	// B15: encode error must not leak the task token in actDef.running.
	leaked := 0
	actDef.running.Range(func(_, _ any) bool {
		leaked++
		return true
	})
	require.Zero(t, leaked, "actDef.running must delete task token on encode error")
}

// TestActivity_WithArgsHeartbeatDetailsDoesNotMutateArgs verifies B3 non-mutation.
func TestActivity_WithArgsHeartbeatDetailsDoesNotMutateArgs(t *testing.T) {
	var s testsuite.WorkflowTestSuite
	env := s.NewTestActivityEnvironment()

	argPayload, err := converter.GetDefaultDataConverter().ToPayload("input-1")
	require.NoError(t, err)
	hbPayload, err := converter.GetDefaultDataConverter().ToPayload("progress-1")
	require.NoError(t, err)
	env.SetHeartbeatDetails(&commonpb.Payloads{Payloads: []*commonpb.Payload{hbPayload}})

	codec := &captureEncodeCodec{encodeErr: errors.New("stop")}
	actDef := NewActivityDefinition(codec, &failingExecPool{}, slog.New(slog.DiscardHandler), false)

	env.RegisterActivityWithOptions(actDef.execute, tActivity.RegisterOptions{Name: "ArgAct"})

	backing := make([]*commonpb.Payload, 1, 4)
	backing[0] = argPayload
	args := &commonpb.Payloads{Payloads: backing}

	_, execErr := env.ExecuteActivity("ArgAct", args)
	require.ErrorContains(t, execErr, "stop")

	require.Len(t, args.Payloads, 1, "Activity.execute must not mutate caller args.Payloads in place")
	require.Len(t, codec.encoded, 1)
	require.Len(t, codec.encoded[0].Payloads.Payloads, 2)
}

// TestLocalActivity_UsesInterceptorHeaders verifies B37 header propagation in ExecuteLA.
func TestLocalActivity_UsesInterceptorHeaders(t *testing.T) {
	var s testsuite.WorkflowTestSuite
	env := s.NewTestActivityEnvironment()

	tracePayload, err := converter.GetDefaultDataConverter().ToPayload("trace-123")
	require.NoError(t, err)

	codec := &captureEncodeCodec{encodeErr: errors.New("stop")}
	laDef := NewLocalActivityFn(codec, &failingExecPool{}, slog.New(slog.DiscardHandler))

	wrappedLA := func(ctx context.Context, hdr *commonpb.Header, args *commonpb.Payloads) (*commonpb.Payloads, error) {
		ctx = context.WithValue(ctx, api.HeaderContextKey, map[string]*commonpb.Payload{
			"_tracer": tracePayload,
		})
		return laDef.ExecuteLA(ctx, hdr, args)
	}

	env.RegisterActivityWithOptions(wrappedLA, tActivity.RegisterOptions{Name: "LocalAct"})

	_, execErr := env.ExecuteActivity("LocalAct", (*commonpb.Header)(nil), (*commonpb.Payloads)(nil))
	require.ErrorContains(t, execErr, "stop")

	require.Len(t, codec.encoded, 1)
	require.NotNil(t, codec.encoded[0].Header, "ExecuteLA must use interceptor headers from context when hdr is nil")
	require.Equal(t, tracePayload, codec.encoded[0].Header.Fields["_tracer"])
}

// TestLocalActivity_DoNotCompleteOnReturnIsNonRetryable verifies B37.
func TestLocalActivity_DoNotCompleteOnReturnIsNonRetryable(t *testing.T) {
	replyBytes := marshalProtoFrame(t, &protocolV1.Message{
		Id:      1,
		Failure: &failurepb.Failure{Message: doNotCompleteOnReturn},
	})
	pool := newTestStaticPool(t, func([]byte) ([]byte, byte) {
		return replyBytes, 0
	})
	codec := rrproto.NewCodec(slog.New(slog.DiscardHandler), converter.GetDefaultDataConverter())
	laDef := NewLocalActivityFn(codec, pool, slog.New(slog.DiscardHandler))

	var s testsuite.WorkflowTestSuite
	env := s.NewTestActivityEnvironment()
	env.RegisterActivityWithOptions(laDef.ExecuteLA, tActivity.RegisterOptions{Name: "AsyncLA"})

	_, execErr := env.ExecuteActivity("AsyncLA", (*commonpb.Header)(nil), (*commonpb.Payloads)(nil))
	require.Error(t, execErr)
	assert.NotErrorIs(t, execErr, tActivity.ErrResultPending)

	appErr, ok := errors.AsType[*temporal.ApplicationError](execErr)
	require.True(t, ok, "doNotCompleteOnReturn in local activity must return *temporal.ApplicationError, got %T: %v", execErr, execErr)
	assert.True(t, appErr.NonRetryable())
}

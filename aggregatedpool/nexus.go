package aggregatedpool

import (
	"context"
	stderrors "errors"
	"fmt"
	"log/slog"
	"net/url"
	"sync/atomic"

	"github.com/nexus-rpc/sdk-go/nexus"
	"github.com/temporalio/roadrunner-temporal/v6/api"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	commonpb "go.temporal.io/api/common/v1"
	failurepb "go.temporal.io/api/failure/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/temporalnexus"
)

// nexusOperationErrorType is the ApplicationFailure type for failed Nexus operations.
const nexusOperationErrorType = "OperationError"

// NexusHandler sends Nexus Start and Cancel tasks to PHP through the activity pool.
type NexusHandler struct {
	codec     api.Codec
	pool      api.Pool
	log       *slog.Logger
	namespace string
	seqID     atomic.Uint64
}

// NewNexusHandler constructs a NexusHandler backed by pool.
func NewNexusHandler(codec api.Codec, pool api.Pool, log *slog.Logger, namespace string) *NexusHandler {
	return &NexusHandler{
		codec:     codec,
		pool:      pool,
		log:       log,
		namespace: namespace,
	}
}

type nexusOperation struct {
	nexus.UnimplementedOperation[converter.RawValue, converter.RawValue]
	name        string
	serviceName string
	taskQueue   string
	handler     *NexusHandler
}

func (op *nexusOperation) Name() string {
	return op.name
}

func (op *nexusOperation) Start(ctx context.Context, input converter.RawValue, options nexus.StartOperationOptions) (nexus.HandlerStartOperationResult[converter.RawValue], error) {
	h := op.handler
	h.log.Debug("nexus start operation", "service", op.serviceName, "operation", op.name, tq, op.taskQueue)

	msg := &internal.Message{
		ID: h.seqID.Add(1),
		Command: internal.InvokeNexusOperation{
			Service:         op.serviceName,
			Operation:       op.name,
			Namespace:       h.namespace,
			TaskQueue:       op.taskQueue,
			Endpoint:        nexusEndpoint(ctx),
			RequestID:       options.RequestID,
			Callback:        options.CallbackURL,
			CallbackHeaders: options.CallbackHeader,
			Headers:         options.Header,
			Links:           nexusLinksToInternal(options.Links),
		},
	}

	if p := input.Payload(); p != nil {
		msg.Payloads = &commonpb.Payloads{Payloads: []*commonpb.Payload{p}}
	}

	retMsg, err := h.roundTrip(ctx, op.taskQueue, msg, "nexus start")
	if err != nil {
		return nil, err
	}

	return h.decodeStartReply(ctx, retMsg)
}

func (op *nexusOperation) Cancel(ctx context.Context, token string, options nexus.CancelOperationOptions) error {
	h := op.handler
	h.log.Debug("nexus cancel operation", "service", op.serviceName, "operation", op.name, "token", token, tq, op.taskQueue)

	msg := &internal.Message{
		ID: h.seqID.Add(1),
		Command: internal.CancelNexusOperation{
			Service:        op.serviceName,
			Operation:      op.name,
			Namespace:      h.namespace,
			TaskQueue:      op.taskQueue,
			Endpoint:       nexusEndpoint(ctx),
			OperationToken: token,
			Headers:        options.Header,
		},
	}

	retMsg, err := h.roundTrip(ctx, op.taskQueue, msg, "nexus cancel")
	if err != nil {
		return err
	}

	if retMsg.Failure != nil {
		return temporal.GetDefaultFailureConverter().FailureToError(retMsg.Failure)
	}

	return nil
}

// CreateNexusService creates a nexus.Service that forwards each operation to PHP.
func (h *NexusHandler) CreateNexusService(taskQueue, serviceName string, operationNames []string) (*nexus.Service, error) {
	svc := nexus.NewService(serviceName)
	ops := make([]nexus.RegisterableOperation, 0, len(operationNames))
	for _, name := range operationNames {
		ops = append(ops, &nexusOperation{
			name:        name,
			serviceName: serviceName,
			taskQueue:   taskQueue,
			handler:     h,
		})
	}

	if err := svc.Register(ops...); err != nil {
		return nil, fmt.Errorf("register operations for nexus service %q on task queue %q: %w", serviceName, taskQueue, err)
	}

	return svc, nil
}

// roundTrip sends msg to the worker pool and decodes one reply message.
func (h *NexusHandler) roundTrip(ctx context.Context, taskQueue string, msg *internal.Message, what string) (*internal.Message, error) {
	if temporalnexus.IsNexusOperation(ctx) {
		if mh := temporalnexus.GetMetricsHandler(ctx); mh != nil {
			mh.Gauge(RrMetricName).Update(float64(h.pool.QueueSize()))
			defer mh.Gauge(RrMetricName).Update(float64(h.pool.QueueSize()))
		}
	}

	pl := getPld()
	defer putPld(pl)

	if err := h.codec.Encode(&internal.Context{TaskQueue: taskQueue}, pl, msg); err != nil {
		return nil, newNexusHandlerError(nexus.HandlerErrorTypeInternal, nexus.HandlerErrorRetryBehaviorNonRetryable, "encode "+what+" request", err)
	}

	result, err := h.pool.Exec(ctx, pl, closedStopCh)
	if err != nil {
		return nil, newNexusHandlerError(nexus.HandlerErrorTypeUnavailable, nexus.HandlerErrorRetryBehaviorRetryable, "exec "+what+" request", err)
	}

	raw, err := readResponse(result, errWorkerEmptyResponse)
	if err != nil {
		switch {
		case stderrors.Is(err, errStreamingNotSupported):
			return nil, newNexusHandlerError(nexus.HandlerErrorTypeInternal, nexus.HandlerErrorRetryBehaviorNonRetryable, "streaming is not supported", nil)
		case stderrors.Is(err, errWorkerEmptyResponse):
			return nil, newNexusHandlerError(nexus.HandlerErrorTypeInternal, nexus.HandlerErrorRetryBehaviorRetryable, "nexus worker empty response", nil)
		default:
			return nil, newNexusHandlerError(nexus.HandlerErrorTypeInternal, nexus.HandlerErrorRetryBehaviorUnspecified, "nexus worker exec error", err)
		}
	}

	out := make([]*internal.Message, 0, 1)
	if err := h.codec.Decode(raw, &out); err != nil {
		return nil, newNexusHandlerError(nexus.HandlerErrorTypeInternal, nexus.HandlerErrorRetryBehaviorNonRetryable, "decode "+what+" response", err)
	}

	if len(out) != 1 {
		return nil, newNexusHandlerError(nexus.HandlerErrorTypeInternal, nexus.HandlerErrorRetryBehaviorNonRetryable, "invalid "+what+" worker response", nil)
	}

	return out[0], nil
}

func (h *NexusHandler) decodeStartReply(ctx context.Context, retMsg *internal.Message) (nexus.HandlerStartOperationResult[converter.RawValue], error) {
	switch reply := retMsg.Command.(type) {
	case *internal.NexusOperationStarted:
		forwardNexusLinks(ctx, reply.Links, h.log)
		if reply.Async {
			return &nexus.HandlerStartOperationResultAsync{
				OperationToken: reply.Token,
			}, nil
		}
		var p *commonpb.Payload
		if pls := retMsg.Payloads.GetPayloads(); len(pls) > 0 {
			p = pls[0]
		}
		return &nexus.HandlerStartOperationResultSync[converter.RawValue]{
			Value: converter.NewRawValue(p),
		}, nil
	case nil:
		if retMsg.Failure != nil {
			return nil, nexusErrorFromFailure(retMsg.Failure)
		}
		return nil, newNexusHandlerError(
			nexus.HandlerErrorTypeInternal,
			nexus.HandlerErrorRetryBehaviorNonRetryable,
			"nexus worker reply has neither command nor failure", nil)
	default:
		return nil, newNexusHandlerError(
			nexus.HandlerErrorTypeInternal,
			nexus.HandlerErrorRetryBehaviorNonRetryable,
			fmt.Sprintf("unexpected nexus reply command %T", retMsg.Command), nil)
	}
}

func nexusEndpoint(ctx context.Context) string {
	if !temporalnexus.IsNexusOperation(ctx) {
		return ""
	}

	return temporalnexus.GetOperationInfo(ctx).Endpoint
}

func nexusLinksToInternal(links []nexus.Link) []internal.NexusLink {
	out := make([]internal.NexusLink, 0, len(links))
	for _, l := range links {
		if l.URL == nil {
			continue
		}
		out = append(out, internal.NexusLink{URL: l.URL.String(), Type: l.Type})
	}
	return out
}

func forwardNexusLinks(ctx context.Context, links []internal.NexusLink, log *slog.Logger) {
	if len(links) == 0 {
		return
	}

	out := make([]nexus.Link, 0, len(links))
	for _, l := range links {
		if l.URL == "" || l.Type == "" {
			continue
		}
		u, err := url.Parse(l.URL)
		if err != nil {
			log.Warn("nexus link URL is malformed; skipping", "url", l.URL, "error", err)
			continue
		}
		out = append(out, nexus.Link{URL: u, Type: l.Type})
	}

	if len(out) == 0 {
		return
	}
	if !nexus.IsHandlerContext(ctx) {
		log.Warn("nexus handler ctx missing; response links dropped", "links", len(out))
		return
	}

	nexus.AddHandlerLinks(ctx, out...)
}

// nexusErrorFromFailure converts a Temporal Failure from PHP into the Go SDK error type for StartOperation.
func nexusErrorFromFailure(f *failurepb.Failure) error {
	fc := temporal.GetDefaultFailureConverter()
	if f.GetCanceledFailureInfo() != nil {
		return &nexus.OperationError{
			State:   nexus.OperationStateCanceled,
			Message: f.GetMessage(),
			Cause:   fc.FailureToError(f.GetCause()),
		}
	}

	if app := f.GetApplicationFailureInfo(); app != nil && app.GetType() == nexusOperationErrorType {
		return &nexus.OperationError{
			State:   nexus.OperationStateFailed,
			Message: f.GetMessage(),
			Cause:   fc.FailureToError(f.GetCause()),
		}
	}

	return fc.FailureToError(f)
}

func newNexusHandlerError(typ nexus.HandlerErrorType, retry nexus.HandlerErrorRetryBehavior, message string, cause error) *nexus.HandlerError {
	return &nexus.HandlerError{
		Type:          typ,
		Message:       message,
		RetryBehavior: retry,
		Cause:         cause,
	}
}

package aggregatedpool

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"uuid"

	"github.com/roadrunner-server/errors"
	"github.com/roadrunner-server/goridge/v4/pkg/frame"
	"github.com/roadrunner-server/pool/v2/payload"
	staticPool "github.com/roadrunner-server/pool/v2/pool/static_pool"
	"github.com/temporalio/roadrunner-temporal/v6/api"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	commonpb "go.temporal.io/api/common/v1"
	tActivity "go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
)

var (
	errStreamingNotSupported       = errors.Str("streaming is not supported")
	errWorkerEmptyResponse         = errors.Str("worker empty response")
	errActivityWorkerEmptyResponse = errors.Str("activity worker empty response")
	// closedStopCh immediately stops unexpected stream frames without allocating a channel per exec.
	closedStopCh = func() chan struct{} { //nolint:gochecknoglobals // shared closed stop channel avoids per-exec allocations
		ch := make(chan struct{})
		close(ch)
		return ch
	}()
)

// LocalActivityFn executes local activities through the RoadRunner activity pool.
type LocalActivityFn struct {
	codec api.Codec
	pool  api.Pool
	log   *slog.Logger
	seqID atomic.Uint64
}

// NewLocalActivityFn creates a LocalActivityFn backed by pool.
func NewLocalActivityFn(codec api.Codec, pool api.Pool, log *slog.Logger) *LocalActivityFn {
	return &LocalActivityFn{
		codec: codec,
		pool:  pool,
		log:   log,
	}
}

// ExecuteLA dispatches a local activity invocation to PHP and returns its result payloads.
func (la *LocalActivityFn) ExecuteLA(ctx context.Context, hdr *commonpb.Header, args *commonpb.Payloads) (*commonpb.Payloads, error) {
	const op = errors.Op("activity_pool_execute_activity")

	info := tActivity.GetInfo(ctx)
	info.TaskToken = []byte(uuid.New().String())
	if mh := tActivity.GetMetricsHandler(ctx); mh != nil {
		mh.Gauge(RrMetricName).Update(float64(la.pool.QueueSize()))
		defer mh.Gauge(RrMetricName).Update(float64(la.pool.QueueSize()))
	}

	header := api.ActivityHeadersFromCtx(ctx)
	if header == nil {
		header = hdr
	}

	msg := &internal.Message{
		ID: la.seqID.Add(1),
		Command: internal.InvokeLocalActivity{
			Name: info.ActivityType.Name,
			Info: info,
		},
		Payloads: args,
		Header:   header,
	}

	la.log.Debug("executing local activity fn", "ID", msg.ID, "task-queue", info.TaskQueue, "la ID", info.ActivityID)

	retPld, err := execSingleMessage(ctx, op, la.codec, la.pool, info.TaskQueue, msg, errWorkerEmptyResponse, "invalid local activity worker response")
	if err != nil {
		return nil, err
	}

	if retPld.Failure != nil {
		if retPld.Failure.Message == doNotCompleteOnReturn {
			return nil, temporal.NewNonRetryableApplicationError(
				"local activities do not support doNotCompleteOnReturn",
				"UnsupportedOperation",
				nil,
			)
		}

		return nil, temporal.GetDefaultFailureConverter().FailureToError(retPld.Failure)
	}

	return retPld.Payloads, nil
}

const maxPooledPayloadBufSize = 64 * 1024

var pldP = sync.Pool{ //nolint:gochecknoglobals // shared payload pool reduces allocations across exec calls
	New: func() any {
		return &payload.Payload{}
	},
}

func getPld() *payload.Payload {
	return pldP.Get().(*payload.Payload)
}

func putPld(pld *payload.Payload) {
	pld.Codec = 0
	pld.Flags = 0
	if cap(pld.Context) <= maxPooledPayloadBufSize {
		pld.Context = pld.Context[:0]
	} else {
		pld.Context = nil
	}
	if cap(pld.Body) <= maxPooledPayloadBufSize {
		pld.Body = pld.Body[:0]
	} else {
		pld.Body = nil
	}
	pldP.Put(pld)
}

// execSingleMessage encodes msg, executes it on pool, and decodes one reply message.
func execSingleMessage(
	ctx context.Context,
	op errors.Op,
	codec api.Codec,
	pool api.Pool,
	taskQueue string,
	msg *internal.Message,
	emptyErr error,
	invalidMsg string,
) (*internal.Message, error) {
	pl := getPld()
	defer putPld(pl)

	if err := codec.Encode(&internal.Context{TaskQueue: taskQueue}, pl, msg); err != nil {
		return nil, err
	}

	result, err := pool.Exec(ctx, pl, closedStopCh)
	if err != nil {
		return nil, errors.E(op, err)
	}

	r, err := readResponse(result, emptyErr)
	if err != nil {
		return nil, errors.E(op, err)
	}

	out := make([]*internal.Message, 0, 1)
	if err = codec.Decode(r, &out); err != nil {
		return nil, err
	}

	if len(out) != 1 {
		return nil, errors.E(op, errors.Str(invalidMsg))
	}

	return out[0], nil
}

// readResponse reads one non-streaming reply payload from a pool.Exec result channel.
func readResponse(result chan *staticPool.PExec, emptyErr error) (*payload.Payload, error) {
	select {
	case pld, ok := <-result:
		if !ok || pld == nil {
			return nil, emptyErr
		}
		if pld.Error() != nil {
			return nil, pld.Error()
		}
		raw := pld.Payload()
		if raw == nil {
			return nil, emptyErr
		}
		if raw.Flags&frame.STREAM != 0 {
			return nil, errStreamingNotSupported
		}

		return raw, nil
	default:
		return nil, emptyErr
	}
}

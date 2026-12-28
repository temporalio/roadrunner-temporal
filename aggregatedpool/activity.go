package aggregatedpool

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/roadrunner-server/errors"
	"github.com/temporalio/roadrunner-temporal/v6/api"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	commonpb "go.temporal.io/api/common/v1"
	tActivity "go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
)

const (
	doNotCompleteOnReturn        = "doNotCompleteOnReturn"
	RrMetricName          string = "rr_activities_pool_queue_size"
	RrWorkflowsMetricName string = "rr_workflows_pool_queue_size"
)

// Activity dispatches Temporal activity tasks to the RoadRunner activity pool.
type Activity struct {
	codec   api.Codec
	pool    api.Pool
	log     *slog.Logger
	seqID   atomic.Uint64
	running sync.Map

	disableActivityWorkers bool
}

// NewActivityDefinition constructs an Activity executor backed by pool p.
func NewActivityDefinition(ac api.Codec, p api.Pool, log *slog.Logger, disableActivityWorkers bool) *Activity {
	return &Activity{
		log:                    log,
		codec:                  ac,
		pool:                   p,
		disableActivityWorkers: disableActivityWorkers,
	}
}

// GetActivityContext returns the active execution context for taskToken.
func (a *Activity) GetActivityContext(taskToken []byte) (context.Context, error) {
	const op = errors.Op("activity_pool_get_activity_context")
	c, ok := a.running.Load(string(taskToken))
	if !ok {
		return nil, errors.E(op, errors.Str("heartbeat on non running activity"))
	}

	return c.(context.Context), nil
}

func (a *Activity) execute(ctx context.Context, args *commonpb.Payloads) (*commonpb.Payloads, error) {
	const op = errors.Op("activity_pool_execute_activity")

	heartbeatDetails := &commonpb.Payloads{}
	if tActivity.HasHeartbeatDetails(ctx) {
		if err := tActivity.GetHeartbeatDetails(ctx, &heartbeatDetails); err != nil {
			return nil, errors.E(op, err)
		}
	}

	info := tActivity.GetInfo(ctx)
	key := string(info.TaskToken)
	a.running.Store(key, ctx)
	defer a.running.Delete(key)

	if mh := tActivity.GetMetricsHandler(ctx); mh != nil {
		mh.Gauge(RrMetricName).Update(float64(a.pool.QueueSize()))
		defer mh.Gauge(RrMetricName).Update(float64(a.pool.QueueSize()))
	}

	payloads := args
	if len(heartbeatDetails.Payloads) != 0 {
		// Copy into a new Payloads message to handle nil args and avoid mutating caller input.
		payloads = &commonpb.Payloads{
			Payloads: slices.Concat(args.GetPayloads(), heartbeatDetails.Payloads),
		}
	}

	msg := &internal.Message{
		ID: a.seqID.Add(1),
		Command: internal.InvokeActivity{
			Name:             info.ActivityType.Name,
			Info:             info,
			HeartbeatDetails: len(heartbeatDetails.Payloads),
		},
		Payloads: payloads,
		Header:   api.ActivityHeadersFromCtx(ctx),
	}

	retPld, err := execSingleMessage(ctx, op, a.codec, a.pool, info.TaskQueue, msg, errActivityWorkerEmptyResponse, "invalid activity worker response")
	if err != nil {
		return nil, err
	}

	if retPld.Failure != nil {
		if retPld.Failure.Message == doNotCompleteOnReturn {
			return nil, tActivity.ErrResultPending
		}

		return nil, temporal.GetDefaultFailureConverter().FailureToError(retPld.Failure)
	}

	return retPld.Payloads, nil
}

package aggregatedpool

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/temporalio/roadrunner-temporal/v6/api"
	"github.com/temporalio/roadrunner-temporal/v6/canceller"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	"github.com/temporalio/roadrunner-temporal/v6/queue"
	"github.com/temporalio/roadrunner-temporal/v6/registry"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	temporalClient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	bindings "go.temporal.io/sdk/internalbindings"
	"go.temporal.io/sdk/temporal"
)

const destroyWorkflowTimeout = 10 * time.Second

// LaFn executes a local activity on the worker pool.
type LaFn func(ctx context.Context, hdr *commonpb.Header, args *commonpb.Payloads) (*commonpb.Payloads, error)

// seqID is the shared command sequence ID across workflow instances.
var seqID atomic.Uint64 //nolint:gochecknoglobals // shared command sequence ID across workflow instances

func seq() uint64 {
	return seqID.Add(1)
}

// Workflow implements bindings.WorkflowDefinition and bindings.WorkflowDefinitionFactory.
type Workflow struct {
	codec api.Codec
	pool  api.Pool
	rrID  string

	// la executes local activities through the activity pool.
	la LaFn

	env              bindings.WorkflowEnvironment
	header           *commonpb.Header
	mq               *queue.MessageQueue
	ids              *registry.IDRegistry
	seqID            atomic.Uint64
	pipeline         []*internal.Message
	callbacks        []func()
	canceller        *canceller.Canceller
	inLoop           atomic.Bool
	completed        bool
	completedPayload *commonpb.Payloads
	// pendingFlush is true when an inline callback queues a response during dispatch.
	pendingFlush bool

	// Update callbacks keyed by update ID.
	updateCompleteCb map[string]func(res *internal.Message)
	updateValidateCb map[string]func(res *internal.Message)

	// nexusStarted maps an ExecuteNexusOperation message ID to its start token or error.
	nexusStarted *registry.NexusStartedRegistry
	// nexusAbandonOps tracks in-flight Nexus operations configured with CancellationTypeAbandon.
	nexusAbandonOps map[uint64]struct{}

	log *slog.Logger
	mh  temporalClient.MetricsHandler
}

// NewWorkflowDefinition creates a WorkflowDefinitionFactory prototype.
func NewWorkflowDefinition(codec api.Codec, la LaFn, pool api.Pool, log *slog.Logger) *Workflow {
	return &Workflow{
		log:   log,
		la:    la,
		codec: codec,
		pool:  pool,
	}
}

// NewWorkflowDefinition implements bindings.WorkflowDefinitionFactory.
// The Temporal SDK calls this method per workflow execution to allocate isolated state.
func (wp *Workflow) NewWorkflowDefinition() bindings.WorkflowDefinition {
	return &Workflow{
		rrID:             uuid.New().String(),
		la:               wp.la,
		updateCompleteCb: make(map[string]func(res *internal.Message)),
		updateValidateCb: make(map[string]func(res *internal.Message)),
		nexusStarted:     new(registry.NexusStartedRegistry),
		nexusAbandonOps:  make(map[uint64]struct{}),
		pool:             wp.pool,
		codec:            wp.codec,
		log:              wp.log,
	}
}

// Execute starts the workflow asynchronously by queueing StartWorkflow.
func (wp *Workflow) Execute(env bindings.WorkflowEnvironment, header *commonpb.Header, input *commonpb.Payloads) {
	wp.log.Debug("workflow execute", "runID", env.WorkflowInfo().WorkflowExecution.RunID, "workflow info", env.WorkflowInfo())

	wp.mh = env.GetMetricsHandler()
	wp.env = env
	wp.header = header
	wp.seqID.Store(0)
	wp.completed = false
	wp.completedPayload = nil
	wp.canceller = new(canceller.Canceller)
	wp.mq = queue.NewMessageQueue(seq)
	wp.ids = new(registry.IDRegistry)

	env.RegisterCancelHandler(wp.handleCancel)
	env.RegisterSignalHandler(wp.handleSignal)
	env.RegisterQueryHandler(wp.handleQuery)
	env.RegisterUpdateHandler(wp.handleUpdate)

	stwfcmd := internal.StartWorkflow{
		Info:             env.WorkflowInfo(),
		SearchAttributes: wp.extractTypedSearchAttributes(env),
	}

	if lastCompletion := bindings.GetLastCompletionResult(env); lastCompletion != nil && len(lastCompletion.Payloads) != 0 {
		// Copy payloads into a new wrapper so repeated replays do not mutate the history event input.
		input = &commonpb.Payloads{
			Payloads: slices.Concat(input.GetPayloads(), lastCompletion.Payloads),
		}
		stwfcmd.LastCompletion = len(lastCompletion.Payloads)
	}

	wp.mq.PushCommand(stwfcmd, input, wp.header, 0)
}

func (wp *Workflow) extractTypedSearchAttributes(env bindings.WorkflowEnvironment) map[string]*internal.TypedSearchAttribute {
	tsa := env.TypedSearchAttributes()
	if tsa.Size() == 0 {
		return nil
	}

	untyped := tsa.GetUntypedValues()
	parsed := make(map[string]*internal.TypedSearchAttribute, tsa.Size())
	for k, v := range untyped {
		switch k.GetValueType() {
		case enumspb.INDEXED_VALUE_TYPE_UNSPECIFIED:
			continue
		case enumspb.INDEXED_VALUE_TYPE_TEXT:
			s, ok := v.(string)
			if !ok {
				wp.log.Warn("typed search attribute found, but it is not a string", "key", k.GetName())
				continue
			}
			parsed[k.GetName()] = &internal.TypedSearchAttribute{
				Type:  internal.StringType,
				Value: s,
			}
		case enumspb.INDEXED_VALUE_TYPE_KEYWORD:
			s, ok := v.(string)
			if !ok {
				wp.log.Warn("typed search attribute found, but it is not a string[keyword]", "key", k.GetName())
				continue
			}
			parsed[k.GetName()] = &internal.TypedSearchAttribute{
				Type:  internal.KeywordType,
				Value: s,
			}
		case enumspb.INDEXED_VALUE_TYPE_INT:
			i, ok := v.(int64)
			if !ok {
				wp.log.Warn("typed search attribute found, but it is not an int", "key", k.GetName())
				continue
			}
			parsed[k.GetName()] = &internal.TypedSearchAttribute{
				Type:  internal.IntType,
				Value: i,
			}
		case enumspb.INDEXED_VALUE_TYPE_DOUBLE:
			f, ok := v.(float64)
			if !ok {
				wp.log.Warn("typed search attribute found, but it is not a float64", "key", k.GetName())
				continue
			}
			parsed[k.GetName()] = &internal.TypedSearchAttribute{
				Type:  internal.FloatType,
				Value: f,
			}
		case enumspb.INDEXED_VALUE_TYPE_BOOL:
			b, ok := v.(bool)
			if !ok {
				wp.log.Warn("typed search attribute found, but it is not a bool", "key", k.GetName())
				continue
			}
			parsed[k.GetName()] = &internal.TypedSearchAttribute{
				Type:  internal.BoolType,
				Value: b,
			}
		case enumspb.INDEXED_VALUE_TYPE_DATETIME:
			tm, ok := v.(time.Time)
			if !ok {
				wp.log.Warn("typed search attribute found, but it is not a datetime", "key", k.GetName())
				continue
			}
			parsed[k.GetName()] = &internal.TypedSearchAttribute{
				Type:  internal.DatetimeType,
				Value: tm.Format(time.RFC3339),
			}
		case enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST:
			list, ok := v.([]string)
			if !ok {
				wp.log.Warn("typed search attribute found, but it is not a []string", "key", k.GetName())
				continue
			}
			parsed[k.GetName()] = &internal.TypedSearchAttribute{
				Type:  internal.KeywordListType,
				Value: list,
			}
		}
	}

	return parsed
}

// OnWorkflowTaskStarted runs queued callbacks, flushes commands to PHP, and drains returned commands.
func (wp *Workflow) OnWorkflowTaskStarted(t time.Duration) {
	wp.inLoop.Store(true)
	defer wp.inLoop.Store(false)

	wp.log.Debug("workflow task started", "time", t)

	// Keep an index loop because callbacks such as retryLocalActivity can append during iteration.
	for i := 0; i < len(wp.callbacks); i++ {
		wp.callbacks[i]()
	}
	clear(wp.callbacks)
	wp.callbacks = nil

	if err := wp.flushQueue(); err != nil {
		panic(err)
	}

	if err := wp.drainPipeline(); err != nil {
		clear(wp.pipeline)
		wp.pipeline = nil
		panic(err)
	}
}

// deliverInline reports whether the workflow loop is active and can queue a response immediately.
// It sets pendingFlush so drainPipeline flushes the queued response after the current batch finishes.
func (wp *Workflow) deliverInline() bool {
	if !wp.inLoop.Load() {
		return false
	}

	wp.pendingFlush = true

	return true
}

// drainPipeline processes all queued messages and flushes responses queued by inline callbacks.
func (wp *Workflow) drainPipeline() error {
	for {
		for len(wp.pipeline) > 0 {
			msg := wp.pipeline[0]
			wp.pipeline[0] = nil
			wp.pipeline = wp.pipeline[1:]

			if !msg.IsCommand() {
				continue
			}

			if msg.UndefinedResponse() {
				return fmt.Errorf("undefined response: %s", msg.Command.(*internal.UndefinedResponse).Message)
			}

			if err := wp.handleMessage(msg); err != nil {
				return err
			}

			if wp.completed {
				clear(wp.pipeline)
				wp.pipeline = nil
				wp.pendingFlush = false
				return nil
			}
		}

		// Release the backing array when drained so cached workflows do not retain message memory.
		wp.pipeline = nil

		if !wp.pendingFlush {
			return nil
		}

		wp.pendingFlush = false

		if err := wp.flushQueue(); err != nil {
			return err
		}
	}
}

// StackTrace returns the workflow stack trace from the PHP worker.
func (wp *Workflow) StackTrace() string {
	result, err := wp.runCommand(
		context.Background(),
		internal.GetStackTrace{
			RunID: wp.env.WorkflowInfo().WorkflowExecution.RunID,
		},
		nil,
		wp.header,
	)
	if err != nil {
		return err.Error()
	}

	if result.Failure != nil {
		return wp.failureConverter().FailureToError(result.Failure).Error()
	}

	if len(result.Payloads.GetPayloads()) == 0 {
		return ""
	}

	var stacktrace string
	if err = wp.env.GetDataConverter().FromPayload(result.Payloads.Payloads[0], &stacktrace); err != nil {
		return err.Error()
	}

	return stacktrace
}

// Close releases workflow state and sends DestroyWorkflow with a bounded timeout.
func (wp *Workflow) Close() {
	wp.log.Debug("close workflow", "RunID", wp.env.WorkflowInfo().WorkflowExecution.RunID)

	clear(wp.updateCompleteCb)
	clear(wp.updateValidateCb)
	clear(wp.nexusAbandonOps)
	clear(wp.callbacks)
	wp.callbacks = nil
	clear(wp.pipeline)
	wp.pipeline = nil

	ctx, cancel := context.WithTimeout(context.Background(), destroyWorkflowTimeout)
	defer cancel()

	_, _ = wp.runCommand(ctx, internal.DestroyWorkflow{RunID: wp.env.WorkflowInfo().WorkflowExecution.RunID}, nil, wp.header)
	wp.mq.Flush()
}

func (wp *Workflow) failureConverter() converter.FailureConverter {
	if wp.env != nil {
		if fc := wp.env.GetFailureConverter(); fc != nil {
			return fc
		}
	}

	return temporal.GetDefaultFailureConverter()
}

func (wp *Workflow) completedPayloads() (*commonpb.Payloads, error) {
	if wp.completedPayload != nil {
		return wp.completedPayload, nil
	}

	p, err := wp.env.GetDataConverter().ToPayloads(completed)
	if err != nil {
		return nil, err
	}

	wp.completedPayload = p
	return p, nil
}

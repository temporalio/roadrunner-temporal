package aggregatedpool

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/roadrunner-server/errors"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	commonpb "go.temporal.io/api/common/v1"
	bindings "go.temporal.io/sdk/internalbindings"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	completed string = "completed"
	// valExec requests update validation and execution in one round-trip.
	valExec string = "validate_execute"
)

func (wp *Workflow) getContext() *internal.Context {
	return &internal.Context{
		TaskQueue:              wp.env.WorkflowInfo().TaskQueueName,
		TickTime:               wp.env.Now().Format(time.RFC3339),
		Replay:                 wp.env.IsReplaying(),
		HistoryLen:             wp.env.WorkflowInfo().GetCurrentHistoryLength(),
		HistorySize:            wp.env.WorkflowInfo().GetCurrentHistorySize(),
		ContinueAsNewSuggested: wp.env.WorkflowInfo().GetContinueAsNewSuggested(),
		RrID:                   wp.rrID,
	}
}

func (wp *Workflow) handleUpdate(name string, id string, input *commonpb.Payloads, header *commonpb.Header, callbacks bindings.UpdateCallbacks) {
	wp.log.Debug("update request received", "RunID", wp.env.WorkflowInfo().WorkflowExecution.RunID, "name", name, "id", id)

	rid := wp.env.WorkflowInfo().WorkflowExecution.RunID

	// Append directly to wp.callbacks to keep exact protocol arrival order across replays.
	wp.callbacks = append(wp.callbacks, func() {
		wp.updateValidateCb[id] = func(msg *internal.Message) {
			wp.log.Debug("validate request callback", "RunID", wp.env.WorkflowInfo().WorkflowExecution.RunID, "name", name, "id", id, "is_replaying", wp.env.IsReplaying(), "result", msg)
			if !wp.env.IsReplaying() && msg.Failure != nil {
				callbacks.Reject(wp.failureConverter().FailureToError(msg.Failure))
				return
			}

			callbacks.Accept()
		}

		wp.updateCompleteCb[id] = func(msg *internal.Message) {
			wp.log.Debug("update request callback", "RunID", wp.env.WorkflowInfo().WorkflowExecution.RunID, "name", name, "id", id, "result", msg)
			if msg.Failure != nil {
				callbacks.Complete(nil, wp.failureConverter().FailureToError(msg.Failure))
				return
			}

			callbacks.Complete(msg.Payloads, nil)
		}

		wp.mq.PushCommand(
			&internal.InvokeUpdate{
				RunID:    rid,
				UpdateID: id,
				Name:     name,
				Type:     valExec,
				Replay:   wp.env.IsReplaying(),
			},
			input,
			header,
			0,
		)
	})
}

func (wp *Workflow) handleCancel() {
	wp.mq.PushCommand(
		internal.CancelWorkflow{
			RunID: wp.env.WorkflowInfo().WorkflowExecution.RunID,
			Cause: wp.env.GetCancellationReason(),
		},
		nil,
		wp.header,
		0,
	)
}

func (wp *Workflow) handleSignal(name string, input *commonpb.Payloads, header *commonpb.Header) error {
	wp.log.Debug("signal request", "RunID", wp.env.WorkflowInfo().WorkflowExecution.RunID, "name", name)
	wp.mq.PushCommand(
		internal.InvokeSignal{
			RunID: wp.env.WorkflowInfo().WorkflowExecution.RunID,
			Name:  name,
		},
		input,
		header,
		0,
	)

	return nil
}

func (wp *Workflow) handleQuery(queryType string, queryArgs *commonpb.Payloads, header *commonpb.Header) (*commonpb.Payloads, error) {
	const op = errors.Op("workflow_process_handle_query")

	wp.log.Debug("query request", "RunID", wp.env.WorkflowInfo().WorkflowExecution.RunID, "name", queryType)

	result, err := wp.runCommand(context.Background(), internal.InvokeQuery{
		RunID: wp.env.WorkflowInfo().WorkflowExecution.RunID,
		Name:  queryType,
	}, queryArgs, header)
	if err != nil {
		return nil, errors.E(op, err)
	}

	if result.Failure != nil {
		// Return the Temporal error unwrapped so the SDK preserves failure type, details, and cause.
		return nil, wp.failureConverter().FailureToError(result.Failure)
	}

	return result.Payloads, nil
}

func (wp *Workflow) handleMessage(msg *internal.Message) error {
	const op = errors.Op("handleMessage")

	switch command := msg.Command.(type) {
	case *internal.ExecuteActivity:
		wp.handleExecuteActivity(msg, command)

	case *internal.ExecuteLocalActivity:
		wp.log.Debug("local activity request", "ID", msg.ID)
		params := command.LocalActivityParams(wp.env, wp.la, msg.Payloads, msg.Header)
		wp.executeLocalActivity(msg.ID, params)

	case *internal.ExecuteChildWorkflow:
		wp.handleExecuteChildWorkflow(msg, command)

	case *internal.GetChildWorkflowExecution:
		wp.handleGetChildWorkflowExecution(msg, command)

	case *internal.NewTimer:
		wp.handleNewTimer(msg, command)

	case *internal.GetVersion:
		return wp.handleGetVersion(msg, command)

	case *internal.SideEffect:
		return wp.handleSideEffect(msg, command)

	case *internal.UpdateCompleted:
		return wp.handleUpdateCompleted(msg, command)

	case *internal.UpdateValidated:
		return wp.handleUpdateValidated(msg, command)

	case *internal.CompleteWorkflow:
		return wp.handleCompleteWorkflow(msg)

	case *internal.ContinueAsNew:
		return wp.handleContinueAsNew(msg, command)

	case *internal.UpsertWorkflowSearchAttributes:
		wp.log.Debug("upsert search attributes request", "ID", msg.ID)
		if err := wp.env.UpsertSearchAttributes(command.SearchAttributes, nil); err != nil {
			return errors.E(op, err)
		}

	case *internal.UpsertWorkflowTypedSearchAttributes:
		return wp.handleUpsertTypedSearchAttributes(msg, command)

	case *internal.SignalExternalWorkflow:
		wp.log.Debug("signal external workflow request", "ID", msg.ID)
		wp.env.SignalExternalWorkflow(
			command.Namespace,
			command.WorkflowID,
			command.RunID,
			command.Signal,
			msg.Payloads,
			nil,
			msg.Header,
			command.ChildWorkflowOnly,
			nil,
			wp.createCallback(msg.ID, "SignalExternalWorkflow"),
		)

	case *internal.CancelExternalWorkflow:
		wp.log.Debug("cancel external workflow request", "ID", msg.ID)
		wp.env.RequestCancelExternalWorkflow(
			command.Namespace,
			command.WorkflowID,
			command.RunID,
			command.Reason,
			nil,
			wp.createCallback(msg.ID, "CancelExternalWorkflow"),
		)

	case *internal.Cancel:
		return wp.handleCancelCommand(msg, command)

	case *internal.Panic:
		wp.log.Debug("panic", "failure", msg.Failure.String())
		// Return unwrapped so Temporal receives the exact failure error.
		return wp.failureConverter().FailureToError(msg.Failure)

	case *internal.UpsertMemo:
		wp.log.Debug("upsert memo request", "ID", msg.ID, "memos", command.Memo)
		if len(command.Memo) == 0 {
			return nil
		}
		if err := wp.env.UpsertMemo(command.Memo, nil); err != nil {
			return errors.E(op, err)
		}

	case *internal.ExecuteNexusOperation:
		return wp.handleExecuteNexusOperation(msg, command)

	case *internal.GetNexusOperationStarted:
		wp.handleGetNexusOperationStarted(msg, command)

	default:
		return errors.E(op, errors.Str("undefined command"))
	}

	return nil
}

func (wp *Workflow) handleExecuteActivity(msg *internal.Message, command *internal.ExecuteActivity) {
	wp.log.Debug("activity request", "ID", msg.ID)
	params := command.ActivityParams(wp.env, msg.Payloads, msg.Header)

	var finished bool
	cb := wp.createCallback(msg.ID, "activity")
	activityID := wp.env.ExecuteActivity(params, func(result *commonpb.Payloads, err error) {
		finished = true
		cb(result, err)
	})
	if finished {
		return
	}

	wp.canceller.Register(msg.ID, func() error {
		wp.log.Debug("canceling activity", "activityID", activityID.String())
		wp.env.RequestCancelActivity(activityID)
		return nil
	})
}

func (wp *Workflow) handleExecuteChildWorkflow(msg *internal.Message, command *internal.ExecuteChildWorkflow) {
	msgID := msg.ID
	wp.log.Debug("execute child workflow request", "ID", msgID)
	params := command.WorkflowParams(wp.env, msg.Payloads, msg.Header)

	// Always generate a deterministic child workflow ID when none is provided.
	if params.WorkflowID == "" {
		nextID := wp.seqID.Add(1)
		params.WorkflowID = wp.env.WorkflowInfo().WorkflowExecution.RunID + "_" + strconv.FormatUint(nextID, 10)
	}

	namespace := params.Namespace
	workflowID := params.WorkflowID

	var (
		started         bool
		startedCalled   bool
		cancelRequested bool
		finished        bool
		returned        bool
		inlineErr       error
	)
	completionCb := wp.createCallback(msgID, "ExecuteChildWorkflow")

	wp.env.ExecuteChildWorkflow(
		params,
		func(result *commonpb.Payloads, err error) {
			finished = true
			if err != nil {
				inlineErr = err
			}
			if returned {
				wp.ids.Discard(msgID)
			}
			completionCb(result, err)
		},
		func(r bindings.WorkflowExecution, e error) {
			startedCalled = true
			if e == nil {
				started = true
				if cancelRequested && !finished {
					// Defer cancellation until workflow task execution so command state matches sdk-go.
					cancelChild := func() {
						if !finished {
							wp.env.RequestCancelChildWorkflow(namespace, workflowID, "")
						}
					}
					if wp.inLoop.Load() {
						cancelChild()
					} else {
						wp.callbacks = append(wp.callbacks, cancelChild)
					}
				}
			}
			wp.ids.Push(msgID, r, e)
		},
	)
	returned = true

	if finished {
		if !startedCalled && inlineErr != nil {
			wp.ids.Push(msgID, bindings.WorkflowExecution{}, inlineErr)
		}
		return
	}

	wp.canceller.Register(msgID, func() error {
		if finished {
			return nil
		}
		if started {
			wp.env.RequestCancelChildWorkflow(namespace, workflowID, "")
			return nil
		}
		cancelRequested = true
		return nil
	})
}

func (wp *Workflow) handleGetChildWorkflowExecution(msg *internal.Message, command *internal.GetChildWorkflowExecution) {
	msgID := msg.ID
	targetID := command.ID
	wp.log.Debug("get child workflow execution request", "ID", msgID)
	wp.ids.Listen(targetID, func(w bindings.WorkflowExecution, err error) {
		defer wp.ids.Discard(targetID)
		cl := wp.createCallback(msgID, "GetChildWorkflow")

		if err != nil {
			cl(nil, err)
			return
		}

		p, er := wp.env.GetDataConverter().ToPayloads(w)
		if er != nil {
			cl(nil, er)
			return
		}

		cl(p, nil)
	})
}

func (wp *Workflow) handleNewTimer(msg *internal.Message, command *internal.NewTimer) {
	wp.log.Debug("timer request", "ID", msg.ID)
	timerID := wp.env.NewTimer(command.ToDuration(), workflow.TimerOptions{
		Summary: command.Summary,
	}, nil, wp.createCallback(msg.ID, "NewTimer"))
	if timerID == nil {
		return
	}

	wp.canceller.Register(msg.ID, func() error {
		wp.log.Debug("cancel timer request", "timerID", timerID.String())
		wp.env.RequestCancelTimer(*timerID)
		return nil
	})
}

func (wp *Workflow) handleGetVersion(msg *internal.Message, command *internal.GetVersion) error {
	const op = errors.Op("handleMessage")

	wp.log.Debug("get version request", "ID", msg.ID)
	version := wp.env.GetVersion(
		command.ChangeID,
		workflow.Version(command.MinSupported),
		workflow.Version(command.MaxSupported),
		nil,
	)

	result, err := wp.env.GetDataConverter().ToPayloads(version)
	if err != nil {
		return errors.E(op, err)
	}

	wp.mq.PushResponse(msg.ID, result, 0)
	if err = wp.flushQueue(); err != nil {
		return errors.E(op, err)
	}

	return nil
}

func (wp *Workflow) handleSideEffect(msg *internal.Message, command *internal.SideEffect) error {
	msgID := msg.ID
	payloads := msg.Payloads
	wp.log.Debug("side-effect request", "ID", msgID)

	var flushErr error
	wp.env.SideEffect(
		func() (*commonpb.Payloads, error) {
			return payloads, nil
		},
		func(result *commonpb.Payloads, err error) {
			wp.log.Debug("executing side-effect callback", "ID", msgID)
			if err != nil {
				wp.mq.PushError(msgID, wp.failureConverter().ErrorToFailure(err), 0)
				wp.pendingFlush = true
				return
			}

			wp.mq.PushResponse(msgID, result, 0)
			flushErr = wp.flushQueue()
		},
		command.Summary,
		nil,
	)

	return flushErr
}

func (wp *Workflow) handleUpdateCompleted(msg *internal.Message, command *internal.UpdateCompleted) error {
	wp.log.Debug("complete update request", "update id", command.ID)

	if command.ID == "" {
		wp.log.Error("update id is empty, can't complete update", "workflow id", wp.env.WorkflowInfo().WorkflowExecution.ID, "run id", wp.env.WorkflowInfo().WorkflowExecution.RunID)
		return errors.Str("update id is empty, can't complete update")
	}

	cb, ok := wp.updateCompleteCb[command.ID]
	if !ok {
		// Ignore unknown update IDs because stale replies can arrive after rejection or close.
		wp.log.Warn("no such update ID, can't complete update", "requested id", command.ID)
		return nil
	}

	cb(msg)
	delete(wp.updateCompleteCb, command.ID)
	return nil
}

func (wp *Workflow) handleUpdateValidated(msg *internal.Message, command *internal.UpdateValidated) error {
	wp.log.Debug("validate update request", "update id", command.ID)

	if command.ID == "" {
		wp.log.Error("update id is empty, can't validate update", "workflow id", wp.env.WorkflowInfo().WorkflowExecution.ID, "run id", wp.env.WorkflowInfo().WorkflowExecution.RunID)
		return errors.Str("update id is empty, can't validate update")
	}

	cb, ok := wp.updateValidateCb[command.ID]
	if !ok {
		// Ignore unknown update IDs because stale replies can arrive after close.
		wp.log.Warn("no such update ID, can't validate update", "requested id", command.ID)
		return nil
	}

	cb(msg)
	delete(wp.updateValidateCb, command.ID)
	// Delete updateCompleteCb only when validation actually rejected the update (never during replay).
	if msg.Failure != nil && !wp.env.IsReplaying() {
		delete(wp.updateCompleteCb, command.ID)
	}
	return nil
}

func (wp *Workflow) handleCompleteWorkflow(msg *internal.Message) error {
	const op = errors.Op("handleMessage")

	wp.log.Debug("complete workflow request", "ID", msg.ID)
	result, err := wp.completedPayloads()
	if err != nil {
		return errors.E(op, err)
	}
	wp.mq.PushResponse(msg.ID, result, 0)
	wp.completed = true

	if msg.Failure == nil {
		wp.env.Complete(msg.Payloads, nil)
		return nil
	}

	wp.env.Complete(nil, wp.failureConverter().FailureToError(msg.Failure))
	return nil
}

func (wp *Workflow) handleContinueAsNew(msg *internal.Message, command *internal.ContinueAsNew) error {
	const op = errors.Op("handleMessage")

	wp.log.Debug("continue-as-new request", "ID", msg.ID, "name", command.Name)
	result, err := wp.completedPayloads()
	if err != nil {
		return errors.E(op, err)
	}
	wp.mq.PushResponse(msg.ID, result, 0)
	wp.completed = true

	wp.env.Complete(nil, &workflow.ContinueAsNewError{
		WorkflowType: &bindings.WorkflowType{
			Name: command.Name,
		},
		Input:               msg.Payloads,
		Header:              msg.Header,
		TaskQueueName:       command.Options.TaskQueueName,
		WorkflowRunTimeout:  command.Options.WorkflowRunTimeout,
		WorkflowTaskTimeout: command.Options.WorkflowTaskTimeout,
	})
	return nil
}

func (wp *Workflow) handleCancelCommand(msg *internal.Message, command *internal.Cancel) error {
	const op = errors.Op("handleMessage")

	wp.log.Debug("cancel request", "ID", msg.ID)
	if err := wp.canceller.Cancel(command.CommandIDs...); err != nil {
		return errors.E(op, err)
	}

	result, err := wp.completedPayloads()
	if err != nil {
		return errors.E(op, err)
	}
	wp.mq.PushResponse(msg.ID, result, 0)
	wp.pendingFlush = true
	return nil
}

func (wp *Workflow) handleUpsertTypedSearchAttributes(msg *internal.Message, command *internal.UpsertWorkflowTypedSearchAttributes) error {
	const op = errors.Op("handleMessage")

	wp.log.Debug("upsert typed search attributes request", "ID", msg.ID, "search_attributes", command.SearchAttributes)
	sau := make([]temporal.SearchAttributeUpdate, 0, len(command.SearchAttributes))

	for k, v := range command.SearchAttributes {
		if v == nil {
			wp.log.Warn("field value is not set", "key", k)
			continue
		}
		if v.Operation != internal.TypedSearchAttributeOperationUnset && v.Value == nil {
			wp.log.Warn("field value is not set", "key", k)
			continue
		}

		update, err := wp.buildTypedSearchAttributeUpdate(k, v)
		if err != nil {
			return errors.E(op, err)
		}
		if update != nil {
			sau = append(sau, update)
		}
	}

	if len(sau) == 0 {
		wp.log.Warn("search attributes called, but no attributes were set")
		return nil
	}

	if err := wp.env.UpsertTypedSearchAttributes(temporal.NewSearchAttributes(sau...), nil); err != nil {
		return errors.E(op, err)
	}

	return nil
}

func (wp *Workflow) buildTypedSearchAttributeUpdate(k string, v *internal.TypedSearchAttribute) (temporal.SearchAttributeUpdate, error) {
	switch v.Type {
	case internal.BoolType:
		if v.Operation == internal.TypedSearchAttributeOperationUnset {
			return temporal.NewSearchAttributeKeyBool(k).ValueUnset(), nil
		}
		if tt, ok := v.Value.(bool); ok {
			return temporal.NewSearchAttributeKeyBool(k).ValueSet(tt), nil
		}
		wp.log.Warn("field value is not a bool type", "key", k, "value", v.Value)

	case internal.FloatType:
		if v.Operation == internal.TypedSearchAttributeOperationUnset {
			return temporal.NewSearchAttributeKeyFloat64(k).ValueUnset(), nil
		}
		if tt, ok := v.Value.(float64); ok {
			return temporal.NewSearchAttributeKeyFloat64(k).ValueSet(tt), nil
		}
		wp.log.Warn("field value is not a float64 type", "key", k, "value", v.Value)

	case internal.IntType:
		if v.Operation == internal.TypedSearchAttributeOperationUnset {
			return temporal.NewSearchAttributeKeyInt64(k).ValueUnset(), nil
		}
		switch ti := v.Value.(type) {
		case int64:
			return temporal.NewSearchAttributeKeyInt64(k).ValueSet(ti), nil
		case float64:
			return temporal.NewSearchAttributeKeyInt64(k).ValueSet(int64(ti)), nil
		case string:
			i, err := strconv.ParseInt(ti, 10, 64)
			if err != nil {
				wp.log.Warn("failed to parse int", "error", err)
				return nil, nil
			}
			return temporal.NewSearchAttributeKeyInt64(k).ValueSet(i), nil
		default:
			wp.log.Warn("field value is not an int type", "key", k, "value", v.Value)
		}

	case internal.KeywordType:
		if v.Operation == internal.TypedSearchAttributeOperationUnset {
			return temporal.NewSearchAttributeKeyKeyword(k).ValueUnset(), nil
		}
		if tt, ok := v.Value.(string); ok {
			return temporal.NewSearchAttributeKeyKeyword(k).ValueSet(tt), nil
		}
		wp.log.Warn("field value is not a string type", "key", k, "value", v.Value)

	case internal.KeywordListType:
		if v.Operation == internal.TypedSearchAttributeOperationUnset {
			return temporal.NewSearchAttributeKeyKeywordList(k).ValueUnset(), nil
		}
		switch tt := v.Value.(type) {
		case []any:
			res := make([]string, 0, len(tt))
			for _, elem := range tt {
				if s, ok := elem.(string); ok {
					res = append(res, s)
				}
			}
			return temporal.NewSearchAttributeKeyKeywordList(k).ValueSet(res), nil
		default:
			wp.log.Warn("field value is not a []string (strings array) type", "key", k, "value", v.Value)
		}

	case internal.StringType:
		if v.Operation == internal.TypedSearchAttributeOperationUnset {
			return temporal.NewSearchAttributeKeyString(k).ValueUnset(), nil
		}
		if tt, ok := v.Value.(string); ok {
			return temporal.NewSearchAttributeKeyString(k).ValueSet(tt), nil
		}
		wp.log.Warn("field value is not a string type", "key", k, "value", v.Value)

	case internal.DatetimeType:
		if v.Operation == internal.TypedSearchAttributeOperationUnset {
			return temporal.NewSearchAttributeKeyTime(k).ValueUnset(), nil
		}
		if tt, ok := v.Value.(string); ok {
			tm, err := time.Parse(time.RFC3339, tt)
			if err != nil {
				return nil, fmt.Errorf("failed to parse time into RFC3339: %w", err)
			}
			return temporal.NewSearchAttributeKeyTime(k).ValueSet(tm), nil
		}
		wp.log.Warn("datetime field value is not a string type", "key", k, "value", v.Value)
	}

	return nil, nil
}

func (wp *Workflow) handleExecuteNexusOperation(msg *internal.Message, command *internal.ExecuteNexusOperation) error {
	const op = errors.Op("handleMessage")

	msgID := msg.ID
	wp.log.Debug("nexus operation request",
		"ID", msgID,
		"endpoint", command.Endpoint,
		"service", command.Service,
		"operation", command.Operation,
	)

	params, err := command.NexusOperationParams(msg.Payloads)
	if err != nil {
		return errors.E(op, err)
	}

	var (
		inlineErr error
		started   bool
		returned  bool
	)
	completionCb := wp.createCallback(msgID, "ExecuteNexusOperation")
	startedCb := func(token string, err error) {
		started = true
		if wp.deliverInline() {
			wp.nexusStarted.Push(msgID, token, err)
			return
		}
		wp.callbacks = append(wp.callbacks, func() {
			wp.nexusStarted.Push(msgID, token, err)
		})
	}

	nexusSeq := wp.env.ExecuteNexusOperation(
		params,
		func(result *commonpb.Payload, err error) {
			if err != nil {
				inlineErr = err
			}
			payloads := &commonpb.Payloads{}
			if result != nil {
				payloads.Payloads = []*commonpb.Payload{result}
			}
			completionCb(payloads, err)
			if returned {
				cleanup := func() {
					wp.nexusStarted.Discard(msgID)
					delete(wp.nexusAbandonOps, msgID)
				}
				if wp.inLoop.Load() {
					cleanup()
				} else {
					wp.callbacks = append(wp.callbacks, cleanup)
				}
			}
		},
		startedCb,
	)
	returned = true

	// ExecuteNexusOperation returns 0 when metadata encoding fails and runs the completion callback inline.
	if nexusSeq == 0 {
		if inlineErr != nil {
			wp.nexusStarted.Push(msgID, "", inlineErr)
		}
		return nil
	}

	cancelType := workflow.NexusOperationCancellationType(command.Options.CancellationType)
	if cancelType == workflow.NexusOperationCancellationTypeAbandon {
		if wp.nexusAbandonOps == nil {
			wp.nexusAbandonOps = make(map[uint64]struct{})
		}
		wp.nexusAbandonOps[msgID] = struct{}{}
	}

	wp.canceller.Register(msgID, func() error {
		if cancelType == workflow.NexusOperationCancellationTypeAbandon {
			wp.log.Debug("abandon nexus operation request", "seq", nexusSeq)
			delete(wp.nexusAbandonOps, msgID)
			wp.env.AbandonNexusOperation(nexusSeq)
			// Resolve pending GetNexusOperationStarted without pushing a response for ExecuteNexusOperation's ID,
			// because sdk-php Scope::onRequest already rejected the start request locally.
			if !started {
				wp.nexusStarted.Push(msgID, "", temporal.NewCanceledError())
			}
			wp.nexusStarted.Discard(msgID)
			return nil
		}
		wp.log.Debug("cancel nexus operation request", "seq", nexusSeq)
		wp.env.RequestCancelNexusOperation(nexusSeq)
		return nil
	})

	return nil
}

func (wp *Workflow) handleGetNexusOperationStarted(msg *internal.Message, command *internal.GetNexusOperationStarted) {
	msgID := msg.ID
	targetID := command.ID
	wp.log.Debug("get nexus operation started", "ID", msgID, "startID", targetID)

	delivered := false
	// Discard the entry after consumption so a fast operation stays available until PHP requests it.
	wp.nexusStarted.Listen(targetID, func(token string, err error) {
		delivered = true
		wp.canceller.Discard(msgID)
		defer wp.nexusStarted.Discard(targetID)
		wp.pendingFlush = true
		if err != nil {
			wp.mq.PushError(msgID, wp.failureConverter().ErrorToFailure(err), 0)
			return
		}
		payloads, convErr := wp.env.GetDataConverter().ToPayloads(internal.NexusStartEnvelope{
			Async: token != "",
			Token: token,
		})
		if convErr != nil {
			wp.mq.PushError(msgID, wp.failureConverter().ErrorToFailure(convErr), 0)
			return
		}
		wp.mq.PushResponse(msgID, payloads, 0)
	})

	// Register a canceller only for Abandon operations so TryCancel/WaitRequested/WaitCompleted
	// continue waiting for the SDK's lifecycle callback.
	if !delivered {
		if _, isAbandon := wp.nexusAbandonOps[targetID]; isAbandon {
			wp.canceller.Register(msgID, func() error {
				wp.nexusStarted.Discard(targetID)
				wp.pendingFlush = true
				wp.mq.PushError(msgID, wp.failureConverter().ErrorToFailure(temporal.NewCanceledError()), 0)
				return nil
			})
		}
	}
}

func (wp *Workflow) executeLocalActivity(id uint64, params bindings.ExecuteLocalActivityParams) {
	activityID := wp.env.ExecuteLocalActivity(params, wp.createLocalActivityCallback(id, params))
	wp.canceller.Register(id, func() error {
		wp.log.Debug("canceling local activity", "activityID", activityID.String())
		wp.env.RequestCancelLocalActivity(activityID)
		return nil
	})
}

func (wp *Workflow) retryLocalActivity(id uint64, params bindings.ExecuteLocalActivityParams, backoff time.Duration) {
	timerID := wp.env.NewTimer(backoff, workflow.TimerOptions{Summary: "LocalActivity Backoff"}, nil, func(_ *commonpb.Payloads, err error) {
		if err != nil {
			wp.createCallback(id, "LocalActivity Backoff")(nil, err)
			return
		}
		wp.callbacks = append(wp.callbacks, func() {
			wp.executeLocalActivity(id, params)
		})
	})
	if timerID == nil {
		return
	}

	wp.canceller.Register(id, func() error {
		wp.env.RequestCancelTimer(*timerID)
		return nil
	})
}

func (wp *Workflow) createLocalActivityCallback(id uint64, params bindings.ExecuteLocalActivityParams) bindings.LocalActivityResultHandler {
	callback := func(lar *bindings.LocalActivityResultWrapper) {
		wp.log.Debug("executing local activity callback", "ID", id)
		wp.canceller.Discard(id)

		if lar.Err != nil {
			if lar.Backoff > 0 && !temporal.IsCanceledError(lar.Err) {
				params.Attempt = lar.Attempt + 1
				wp.retryLocalActivity(id, params, lar.Backoff)
				return
			}
			wp.log.Debug("error", "error", lar.Err, "attempt", lar.Attempt, "backoff", lar.Backoff)
			wp.mq.PushError(id, wp.failureConverter().ErrorToFailure(lar.Err), 0)
			return
		}

		wp.log.Debug("pushing local activity response", "ID", id)
		wp.mq.PushResponse(id, lar.Result, 0)
	}

	return func(lar *bindings.LocalActivityResultWrapper) {
		if wp.deliverInline() {
			wp.log.Debug("calling local activity callback IN LOOP", "ID", id)
			callback(lar)
			return
		}

		wp.callbacks = append(wp.callbacks, func() {
			wp.log.Debug("appending local activity callback", "ID", id)
			callback(lar)
		})
	}
}

func (wp *Workflow) createCallback(id uint64, t string) bindings.ResultHandler {
	callback := func(result *commonpb.Payloads, err error) {
		wp.log.Debug("executing callback", "ID", id, "type", t)
		wp.canceller.Discard(id)

		if err != nil {
			wp.log.Debug("error", "error", err, "type", t)
			wp.mq.PushError(id, wp.failureConverter().ErrorToFailure(err), 0)
			return
		}

		wp.log.Debug("pushing response", "ID", id, "type", t)
		wp.mq.PushResponse(id, result, 0)
	}

	return func(result *commonpb.Payloads, err error) {
		// Timer cancel callbacks can run inside the active workflow task loop.
		if wp.deliverInline() {
			wp.log.Debug("calling callback IN LOOP", "ID", id, "type", t)
			callback(result, err)
			return
		}

		wp.callbacks = append(wp.callbacks, func() {
			wp.log.Debug("appending callback", "ID", id, "type", t)
			callback(result, err)
		})
	}
}

// flushQueue sends queued workflow commands to PHP and appends returned commands to wp.pipeline.
func (wp *Workflow) flushQueue() error {
	const op = errors.Op("flush_queue")

	queued := wp.mq.Messages()
	if len(queued) == 0 {
		return nil
	}

	pid := wp.getWorkflowWorkerPid()
	for _, m := range queued {
		m.WorkflowWorkerPID = pid
	}

	if wp.mh != nil {
		wp.mh.Gauge(RrWorkflowsMetricName).Update(float64(wp.pool.QueueSize()))
		defer wp.mh.Gauge(RrWorkflowsMetricName).Update(float64(wp.pool.QueueSize()))
	}

	pl := getPld()
	defer putPld(pl)
	if err := wp.codec.Encode(wp.getContext(), pl, queued...); err != nil {
		return err
	}

	result, err := wp.pool.Exec(context.Background(), pl, closedStopCh)
	if err != nil {
		return err
	}

	r, err := readResponse(result, errWorkerEmptyResponse)
	if err != nil {
		return errors.E(op, err)
	}

	msgs := make([]*internal.Message, 0, 2)
	if err = wp.codec.Decode(r, &msgs); err != nil {
		return err
	}
	wp.mq.Flush()
	wp.pendingFlush = false
	wp.pipeline = append(wp.pipeline, msgs...)

	return nil
}

// runCommand executes one blocking workflow command (query, stack trace, or destroy) on the workflow pool.
func (wp *Workflow) runCommand(ctx context.Context, cmd any, payloads *commonpb.Payloads, header *commonpb.Header) (*internal.Message, error) {
	const op = errors.Op("workflow_process_runcommand")

	msg := &internal.Message{}
	wp.mq.AllocateMessage(cmd, payloads, header, msg, wp.getWorkflowWorkerPid())

	if wp.mh != nil {
		wp.mh.Gauge(RrWorkflowsMetricName).Update(float64(wp.pool.QueueSize()))
		defer wp.mh.Gauge(RrWorkflowsMetricName).Update(float64(wp.pool.QueueSize()))
	}

	pl := getPld()
	defer putPld(pl)
	if err := wp.codec.Encode(wp.getContext(), pl, msg); err != nil {
		return nil, err
	}

	result, err := wp.pool.Exec(ctx, pl, closedStopCh)
	if err != nil {
		return nil, err
	}

	r, err := readResponse(result, errWorkerEmptyResponse)
	if err != nil {
		return nil, errors.E(op, err)
	}

	msgs := make([]*internal.Message, 0, 1)
	if err = wp.codec.Decode(r, &msgs); err != nil {
		return nil, err
	}

	if len(msgs) != 1 {
		return nil, errors.E(op, errors.Str("unexpected pool response"))
	}

	return msgs[0], nil
}

func (wp *Workflow) getWorkflowWorkerPid() int {
	wfw := wp.pool.Workers()
	if len(wfw) > 0 {
		return int(wfw[0].Pid())
	}

	return 0
}

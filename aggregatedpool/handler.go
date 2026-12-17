package aggregatedpool

import (
	"context"
	"fmt"
	"strconv"
	"sync/atomic"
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
	// update types
	valExec string = "validate_execute"
)

// execution context.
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

	// save update name
	wp.updatesQueue[name] = struct{}{}
	rid := wp.env.WorkflowInfo().WorkflowExecution.RunID

	// this callback executed in the OnTick function
	updatesQueueCb := func() {
		// validate callback
		wp.updateValidateCb[id] = func(msg *internal.Message) {
			wp.log.Debug("validate request callback", "RunID", wp.env.WorkflowInfo().WorkflowExecution.RunID, "name", name, "id", id, "is_replaying", wp.env.IsReplaying(), "result", msg)
			if !wp.env.IsReplaying() {
				// before acceptance, we have only one option - reject
				if msg.Failure != nil {
					callbacks.Reject(temporal.GetDefaultFailureConverter().FailureToError(msg.Failure))
					return
				}
			}

			// update should be accepted on validating
			callbacks.Accept()
		}

		// execute callback
		wp.updateCompleteCb[id] = func(msg *internal.Message) {
			wp.log.Debug("update request callback", "RunID", wp.env.WorkflowInfo().WorkflowExecution.RunID, "name", name, "id", id, "result", msg)
			if msg.Failure != nil {
				callbacks.Complete(nil, temporal.GetDefaultFailureConverter().FailureToError(msg.Failure))
				return
			}

			callbacks.Complete(msg.Payloads, nil)
		}

		// push validate command
		wp.mq.PushCommand(
			&internal.InvokeUpdate{
				RunID:    rid,
				UpdateID: id,
				Name:     name,
				Type:     valExec,
			},
			input,
			header,
			wp.getWorkflowWorkerPid(),
		)
	}

	wp.env.QueueUpdate(name, updatesQueueCb)
}

// schedule cancel command
func (wp *Workflow) handleCancel() {
	wp.mq.PushCommand(
		internal.CancelWorkflow{
			RunID: wp.env.WorkflowInfo().WorkflowExecution.RunID,
			Cause: wp.env.GetCancellationReason(),
		},
		nil,
		wp.header,
		wp.getWorkflowWorkerPid(),
	)
}

// schedule the signal processing
func (wp *Workflow) handleSignal(name string, input *commonpb.Payloads, header *commonpb.Header) error {
	wp.log.Debug("signal request", "RunID", wp.env.WorkflowInfo().WorkflowExecution.RunID, "name", name)
	wp.mq.PushCommand(
		internal.InvokeSignal{
			RunID: wp.env.WorkflowInfo().WorkflowExecution.RunID,
			Name:  name,
		},
		input,
		header,
		wp.getWorkflowWorkerPid(),
	)

	return nil
}

// Handle query in blocking mode.
func (wp *Workflow) handleQuery(queryType string, queryArgs *commonpb.Payloads, header *commonpb.Header) (*commonpb.Payloads, error) {
	const op = errors.Op("workflow_process_handle_query")

	wp.log.Debug("query request", "RunID", wp.env.WorkflowInfo().WorkflowExecution.RunID, "name", queryType)

	result, err := wp.runCommand(internal.InvokeQuery{
		RunID: wp.env.WorkflowInfo().WorkflowExecution.RunID,
		Name:  queryType,
	}, queryArgs, header)

	if err != nil {
		return nil, errors.E(op, err)
	}

	if result.Failure != nil {
		return nil, errors.E(op, temporal.GetDefaultFailureConverter().FailureToError(result.Failure))
	}

	return result.Payloads, nil
}

// Workflow incoming command
func (wp *Workflow) handleMessage(msg *internal.Message) error {
	const op = errors.Op("handleMessage")

	switch command := msg.Command.(type) {
	case *internal.ExecuteActivity:
		wp.log.Debug("activity request", "ID", msg.ID)
		params := command.ActivityParams(wp.env, msg.Payloads, msg.Header)
		activityID := wp.env.ExecuteActivity(params, wp.createCallback(msg.ID, "activity"))

		wp.canceller.Register(msg.ID, func() error {
			wp.log.Debug("registering activity canceller", "activityID", activityID.String())
			wp.env.RequestCancelActivity(activityID)
			return nil
		})

	case *internal.ExecuteLocalActivity:
		wp.log.Debug("local activity request", "ID", msg.ID)
		params := command.LocalActivityParams(wp.env, wp.la, msg.Payloads, msg.Header)
		wp.executeLocalActivity(msg.ID, params)

	case *internal.ExecuteChildWorkflow:
		wp.log.Debug("execute child workflow request", "ID", msg.ID)
		params := command.WorkflowParams(wp.env, msg.Payloads, msg.Header)

		// always use deterministic id
		if params.WorkflowID == "" {
			nextID := atomic.AddUint64(&wp.seqID, 1)
			params.WorkflowID = wp.env.WorkflowInfo().WorkflowExecution.RunID + "_" + strconv.FormatUint(nextID, 10)
		}

		wp.env.ExecuteChildWorkflow(params, wp.createCallback(msg.ID, "ExecuteChildWorkflow"), func(r bindings.WorkflowExecution, e error) {
			wp.ids.Push(msg.ID, r, e)
		})

		wp.canceller.Register(msg.ID, func() error {
			wp.env.RequestCancelChildWorkflow(params.Namespace, params.WorkflowID, "")
			return nil
		})

	case *internal.GetChildWorkflowExecution:
		wp.log.Debug("get child workflow execution request", "ID", msg.ID)
		wp.ids.Listen(command.ID, func(w bindings.WorkflowExecution, err error) {
			cl := wp.createCallback(msg.ID, "GetChildWorkflow")

			if err != nil {
				cl(nil, err)
				return
			}

			p, er := wp.env.GetDataConverter().ToPayloads(w)
			if er != nil {
				panic(er)
			}

			cl(p, err)
		})

	case *internal.NewTimer:
		wp.log.Debug("timer request", "ID", msg.ID)
		timerID := wp.env.NewTimer(command.ToDuration(), workflow.TimerOptions{
			Summary: command.Summary,
		}, nil, wp.createCallback(msg.ID, "NewTimer"))
		wp.canceller.Register(msg.ID, func() error {
			if timerID != nil {
				wp.log.Debug("cancel timer request", "timerID", timerID.String())
				wp.env.RequestCancelTimer(*timerID)
			}
			return nil
		})

	case *internal.GetVersion:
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

		wp.mq.PushResponse(msg.ID, result, wp.getWorkflowWorkerPid())
		err = wp.flushQueue()
		if err != nil {
			return errors.E(op, err)
		}

	case *internal.SideEffect:
		wp.log.Debug("side-effect request", "ID", msg.ID)
		wp.env.SideEffect(
			func() (*commonpb.Payloads, error) {
				return msg.Payloads, nil
			},
			wp.createContinuableCallback(msg.ID, "SideEffect"),
			command.Summary,
			nil,
		)

	case *internal.UpdateCompleted:
		wp.log.Debug("complete update request", "update id", command.ID)

		if command.ID == "" {
			wp.log.Error("update id is empty, can't complete update", "workflow id", wp.env.WorkflowInfo().WorkflowExecution.ID, "run id", wp.env.WorkflowInfo().WorkflowExecution.RunID)
			return errors.Str("update id is empty, can't complete update")
		}

		if _, ok := wp.updateCompleteCb[command.ID]; !ok {
			wp.log.Warn("no such update ID, can't complete update", "requested id", command.ID)
			// TODO(rustatian): error here?
			return nil
		}

		wp.updateCompleteCb[command.ID](msg)
		delete(wp.updateCompleteCb, command.ID)

	case *internal.UpdateValidated:
		wp.log.Debug("validate update request", "update id", command.ID)

		if command.ID == "" {
			wp.log.Error("update id is empty, can't validate update", "workflow id", wp.env.WorkflowInfo().WorkflowExecution.ID, "run id", wp.env.WorkflowInfo().WorkflowExecution.RunID)
			return errors.Str("update id is empty, can't validate update")
		}

		if _, ok := wp.updateValidateCb[command.ID]; !ok {
			wp.log.Warn("no such update ID, can't validate update", "requested id", command.ID)
			// TODO(rustatian): error here?
			return nil
		}

		wp.updateValidateCb[command.ID](msg)
		delete(wp.updateValidateCb, command.ID)
		// delete updateCompleteCb in case of error
		if msg.Failure != nil {
			delete(wp.updateCompleteCb, command.ID)
		}

	case *internal.CompleteWorkflow:
		wp.log.Debug("complete workflow request", "ID", msg.ID)
		result, _ := wp.env.GetDataConverter().ToPayloads(completed)
		wp.mq.PushResponse(msg.ID, result, wp.getWorkflowWorkerPid())

		if msg.Failure == nil {
			wp.env.Complete(msg.Payloads, nil)
			return nil
		}

		wp.env.Complete(nil, temporal.GetDefaultFailureConverter().FailureToError(msg.Failure))

	case *internal.ContinueAsNew:
		wp.log.Debug("continue-as-new request", "ID", msg.ID, "name", command.Name)
		result, _ := wp.env.GetDataConverter().ToPayloads(completed)
		wp.mq.PushResponse(msg.ID, result, wp.getWorkflowWorkerPid())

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

	case *internal.UpsertWorkflowSearchAttributes:
		wp.log.Debug("upsert search attributes request", "ID", msg.ID)
		err := wp.env.UpsertSearchAttributes(command.SearchAttributes, nil)
		if err != nil {
			return errors.E(op, err)
		}

	case *internal.UpsertWorkflowTypedSearchAttributes:
		wp.log.Debug("upsert typed search attributes request", "ID", msg.ID, "search_attributes", command.SearchAttributes)
		var sau []temporal.SearchAttributeUpdate

		for k, v := range command.SearchAttributes {
			if v.Operation != internal.TypedSearchAttributeOperationUnset && v.Value == nil {
				wp.log.Warn("field value is not set", "key", k)
				continue
			}

			switch v.Type {
			case internal.BoolType:
				if v.Operation == internal.TypedSearchAttributeOperationUnset {
					sau = append(sau, temporal.NewSearchAttributeKeyBool(k).ValueUnset())
					continue
				}

				if tt, ok := v.Value.(bool); ok {
					sau = append(sau, temporal.NewSearchAttributeKeyBool(k).ValueSet(tt))
				} else {
					wp.log.Warn("field value is not a bool type", "key", k, "value", v.Value)
				}

			case internal.FloatType:
				if v.Operation == internal.TypedSearchAttributeOperationUnset {
					sau = append(sau, temporal.NewSearchAttributeKeyFloat64(k).ValueUnset())
					continue
				}

				if tt, ok := v.Value.(float64); ok {
					sau = append(sau, temporal.NewSearchAttributeKeyFloat64(k).ValueSet(tt))
				} else {
					wp.log.Warn("field value is not a float64 type", "key", k, "value", v.Value)
				}

			case internal.IntType:
				if v.Operation == internal.TypedSearchAttributeOperationUnset {
					sau = append(sau, temporal.NewSearchAttributeKeyInt64(k).ValueUnset())
					continue
				}

				switch ti := v.Value.(type) {
				case float64:
					sau = append(sau, temporal.NewSearchAttributeKeyInt64(k).ValueSet(int64(ti)))
				case string:
					i, err := strconv.ParseInt(ti, 10, 64)
					if err != nil {
						wp.log.Warn("failed to parse int", "error", err)
						continue
					}
					sau = append(sau, temporal.NewSearchAttributeKeyInt64(k).ValueSet(i))
				default:
					wp.log.Warn("field value is not an int type", "key", k, "value", v.Value)
				}

			case internal.KeywordType:
				if v.Operation == internal.TypedSearchAttributeOperationUnset {
					sau = append(sau, temporal.NewSearchAttributeKeyKeyword(k).ValueUnset())
					continue
				}

				if tt, ok := v.Value.(string); ok {
					sau = append(sau, temporal.NewSearchAttributeKeyKeyword(k).ValueSet(tt))
				} else {
					wp.log.Warn("field value is not a string type", "key", k, "value", v.Value)
				}
			case internal.KeywordListType:
				if v.Operation == internal.TypedSearchAttributeOperationUnset {
					sau = append(sau, temporal.NewSearchAttributeKeyKeywordList(k).ValueUnset())
					continue
				}

				switch tt := v.Value.(type) {
				case []any:
					var res []string
					for _, v := range tt {
						if s, ok := v.(string); ok {
							res = append(res, s)
						}
					}
					sau = append(sau, temporal.NewSearchAttributeKeyKeywordList(k).ValueSet(res))
				default:
					wp.log.Warn("field value is not a []string (strings array) type", "key", k, "value", v.Value)
				}

			case internal.StringType:
				if v.Operation == internal.TypedSearchAttributeOperationUnset {
					sau = append(sau, temporal.NewSearchAttributeKeyString(k).ValueUnset())
					continue
				}

				if tt, ok := v.Value.(string); ok {
					sau = append(sau, temporal.NewSearchAttributeKeyString(k).ValueSet(tt))
				} else {
					wp.log.Warn("field value is not a string type", "key", k, "value", v.Value)
				}
			case internal.DatetimeType:
				if v.Operation == internal.TypedSearchAttributeOperationUnset {
					sau = append(sau, temporal.NewSearchAttributeKeyTime(k).ValueUnset())
					continue
				}

				if tt, ok := v.Value.(string); ok {
					tm, err := time.Parse(time.RFC3339, tt)
					if err != nil {
						return errors.E(op, fmt.Errorf("failed to parse time into RFC3339: %w", err))
					}

					sau = append(sau, temporal.NewSearchAttributeKeyTime(k).ValueSet(tm))
				} else {
					wp.log.Warn("bool field value is not a bool type", "key", k, "value", v.Value)
				}
			}
		}

		if len(sau) == 0 {
			wp.log.Warn("search attributes called, but no attributes were set")
			return nil
		}

		err := wp.env.UpsertTypedSearchAttributes(temporal.NewSearchAttributes(sau...), nil)
		if err != nil {
			return errors.E(op, err)
		}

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
		wp.log.Debug("cancel request", "ID", msg.ID)
		err := wp.canceller.Cancel(command.CommandIDs...)
		if err != nil {
			return errors.E(op, err)
		}

		result, _ := wp.env.GetDataConverter().ToPayloads(completed)
		wp.mq.PushResponse(msg.ID, result, wp.getWorkflowWorkerPid())

		err = wp.flushQueue()
		if err != nil {
			return errors.E(op, err)
		}

	case *internal.Panic:
		wp.log.Debug("panic", "failure", msg.Failure.String())
		// do not wrap error to pass it directly to Temporal
		return temporal.GetDefaultFailureConverter().FailureToError(msg.Failure)

	case *internal.UpsertMemo:
		wp.log.Debug("upsert memo request", "ID", msg.ID, "memos", command.Memo)
		if len(command.Memo) == 0 {
			return nil
		}

		err := wp.env.UpsertMemo(command.Memo, nil)
		if err != nil {
			return errors.E(op, err)
		}

	case *internal.ExecuteNexusOperation:
		wp.log.Debug("nexus operation request",
			"ID", msg.ID,
			"endpoint", command.Endpoint,
			"service", command.Service,
			"operation", command.Operation,
		)

		params, err := command.NexusOperationParams(msg.Payloads)
		if err != nil {
			return errors.E(op, err)
		}

		var inlineErr error
		completionCb := wp.createCallback(msg.ID, "ExecuteNexusOperation")
		startedCb := func(token string, err error) {
			if wp.deliverInline() {
				wp.nexusStarted.Push(msg.ID, token, err)
				return
			}
			wp.callbacks = append(wp.callbacks, func() {
				wp.nexusStarted.Push(msg.ID, token, err)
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
			},
			startedCb,
		)

		// ExecuteNexusOperation returns 0 when metadata encoding fails and runs the completion callback inline.
		if nexusSeq == 0 {
			if inlineErr != nil {
				wp.nexusStarted.Push(msg.ID, "", inlineErr)
			}
			break
		}

		cancelType := workflow.NexusOperationCancellationType(command.Options.CancellationType)
		wp.canceller.Register(msg.ID, func() error {
			if cancelType == workflow.NexusOperationCancellationTypeAbandon {
				wp.log.Debug("abandon nexus operation request", "seq", nexusSeq)
				wp.env.AbandonNexusOperation(nexusSeq)
				return nil
			}
			wp.log.Debug("cancel nexus operation request", "seq", nexusSeq)
			wp.env.RequestCancelNexusOperation(nexusSeq)
			return nil
		})

	case *internal.GetNexusOperationStarted:
		wp.log.Debug("get nexus operation started", "ID", msg.ID, "startID", command.ID)

		// Discard the entry after consumption so a fast operation stays available until PHP requests it.
		wp.nexusStarted.Listen(command.ID, func(token string, err error) {
			defer wp.nexusStarted.Discard(command.ID)
			wp.pendingFlush = true
			if err != nil {
				wp.mq.PushError(msg.ID, temporal.GetDefaultFailureConverter().ErrorToFailure(err), wp.getWorkflowWorkerPid())
				return
			}
			payloads, convErr := wp.env.GetDataConverter().ToPayloads(internal.NexusStartEnvelope{
				Async: token != "",
				Token: token,
			})
			if convErr != nil {
				wp.mq.PushError(msg.ID, temporal.GetDefaultFailureConverter().ErrorToFailure(convErr), wp.getWorkflowWorkerPid())
				return
			}
			wp.mq.PushResponse(msg.ID, payloads, wp.getWorkflowWorkerPid())
		})

	default:
		return errors.E(op, errors.Str("undefined command"))
	}

	return nil
}

func (wp *Workflow) executeLocalActivity(id uint64, params bindings.ExecuteLocalActivityParams) {
	activityID := wp.env.ExecuteLocalActivity(params, wp.createLocalActivityCallback(id, params))
	wp.canceller.Register(id, func() error {
		wp.log.Debug("registering local activity canceller", "activityID", activityID.String())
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
	wp.canceller.Register(id, func() error {
		if timerID != nil {
			wp.env.RequestCancelTimer(*timerID)
		}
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
			wp.mq.PushError(id, temporal.GetDefaultFailureConverter().ErrorToFailure(lar.Err), wp.getWorkflowWorkerPid())
			return
		}

		wp.log.Debug("pushing local activity response", "ID", id)
		wp.mq.PushResponse(id, lar.Result, wp.getWorkflowWorkerPid())
	}

	return func(lar *bindings.LocalActivityResultWrapper) {
		// timer cancel callback can happen inside the loop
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
			wp.mq.PushError(id, temporal.GetDefaultFailureConverter().ErrorToFailure(err), wp.getWorkflowWorkerPid())
			return
		}

		wp.log.Debug("pushing response", "ID", id, "type", t)
		// fetch original payload
		wp.mq.PushResponse(id, result, wp.getWorkflowWorkerPid())
	}

	return func(result *commonpb.Payloads, err error) {
		// timer cancel callback can happen inside the loop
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

// callback to be called inside the queue processing, adds new messages at the end of the queue
func (wp *Workflow) createContinuableCallback(id uint64, t string) bindings.ResultHandler {
	return func(result *commonpb.Payloads, err error) {
		wp.log.Debug("executing continuable callback", "ID", id, "type", t)
		wp.canceller.Discard(id)

		if err != nil {
			wp.mq.PushError(id, temporal.GetDefaultFailureConverter().ErrorToFailure(err), wp.getWorkflowWorkerPid())
			return
		}

		wp.mq.PushResponse(id, result, wp.getWorkflowWorkerPid())
		err = wp.flushQueue()
		if err != nil {
			panic(err)
		}
	}
}

// Exchange messages between host and pool processes and add new commands to the queue.
func (wp *Workflow) flushQueue() error {
	const op = errors.Op("flush_queue")

	if len(wp.mq.Messages()) == 0 {
		return nil
	}

	if wp.mh != nil {
		wp.mh.Gauge(RrWorkflowsMetricName).Update(float64(wp.pool.QueueSize()))
		defer wp.mh.Gauge(RrWorkflowsMetricName).Update(float64(wp.pool.QueueSize()))
	}

	pl := getPld()
	defer putPld(pl)
	err := wp.codec.Encode(wp.getContext(), pl, wp.mq.Messages()...)
	if err != nil {
		return err
	}

	ch := make(chan struct{}, 1)
	result, err := wp.pool.Exec(context.Background(), pl, ch)
	if err != nil {
		return err
	}

	r, err := readResponse(result, ch, "worker empty response")
	if err != nil {
		return errors.E(op, err)
	}

	msgs := make([]*internal.Message, 0, 2)
	err = wp.codec.Decode(r, &msgs)
	if err != nil {
		return err
	}
	wp.mq.Flush()
	wp.pendingFlush = false
	wp.pipeline = append(wp.pipeline, msgs...)

	return nil
}

// Run single command and return a single result.
func (wp *Workflow) runCommand(cmd any, payloads *commonpb.Payloads, header *commonpb.Header) (*internal.Message, error) {
	const op = errors.Op("workflow_process_runcommand")
	msg := &internal.Message{}
	// attempt to prevent sending the response from the dead worker

	wp.mq.AllocateMessage(cmd, payloads, header, msg, wp.getWorkflowWorkerPid())

	if wp.mh != nil {
		wp.mh.Gauge(RrMetricName).Update(float64(wp.pool.QueueSize()))
		defer wp.mh.Gauge(RrMetricName).Update(float64(wp.pool.QueueSize()))
	}

	pl := getPld()
	defer putPld(pl)
	err := wp.codec.Encode(wp.getContext(), pl, msg)
	if err != nil {
		return nil, err
	}

	// todo(rustatian): do we need a timeout here??
	ch := make(chan struct{}, 1)
	result, err := wp.pool.Exec(context.Background(), pl, ch)
	if err != nil {
		return nil, err
	}

	r, err := readResponse(result, ch, "worker empty response")
	if err != nil {
		return nil, errors.E(op, err)
	}

	msgs := make([]*internal.Message, 0, 2)
	err = wp.codec.Decode(r, &msgs)
	if err != nil {
		return nil, err
	}

	if len(msgs) != 1 {
		return nil, errors.E(op, errors.Str("unexpected pool response"))
	}

	return msgs[0], nil
}

func (wp *Workflow) getWorkflowWorkerPid() int {
	wp.log.Debug("fetching workflow worker pid")
	wfw := wp.pool.Workers()
	if len(wfw) > 0 {
		wp.log.Debug("workflow worker pid found", "pid", int(wfw[0].Pid()))
		return int(wfw[0].Pid())
	}
	wp.log.Debug("workflow worker pid not found")
	return 0
}

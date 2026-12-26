package rrtemporal

import (
	"context"
	stderr "errors"
	"maps"
	"os"
	"slices"
	"time"

	commonV1 "github.com/roadrunner-server/api-go/v6/common/v1"
	protoApi "github.com/roadrunner-server/api-go/v6/temporal/v1"
	"github.com/roadrunner-server/errors"
	"github.com/temporalio/roadrunner-temporal/v6/aggregatedpool"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/activity"
	tclient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	sdkinterceptor "go.temporal.io/sdk/interceptor"
	sdklog "go.temporal.io/sdk/log"
	sdktemporal "go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

/*
net/rpc method requirements:
- the method's type is exported.
- the method is exported.
- the method has two arguments, both exported (or builtin) types.
- the method's second argument is a pointer.
- the method has return type error.
*/
type rpc struct {
	plugin *Plugin
}

// RecordHeartbeatRequest is sent by an activity to record progress.
type RecordHeartbeatRequest struct {
	TaskToken []byte `json:"taskToken"`
	Details   []byte `json:"details"`
}

// RecordHeartbeatResponse reports whether the activity was canceled, paused, or reset.
// Error carries the cause when Canceled is true without a server cancel request.
type RecordHeartbeatResponse struct {
	Canceled bool   `json:"canceled"`
	Paused   bool   `json:"paused"`
	Reset    bool   `json:"reset"`
	Error    string `json:"error"`
}

// RecordActivityHeartbeat records a heartbeat for a running activity.
func (r *rpc) RecordActivityHeartbeat(in RecordHeartbeatRequest, out *RecordHeartbeatResponse) error {
	details := &commonpb.Payloads{}

	if len(in.Details) != 0 {
		if err := proto.Unmarshal(in.Details, details); err != nil {
			return err
		}
	}

	actDef := r.plugin.getActDef()
	if actDef == nil {
		return errors.Str("no activity definition registered")
	}

	ctx, err := actDef.GetActivityContext(in.TaskToken)
	if err != nil {
		return err
	}

	activity.RecordHeartbeat(ctx, details)

	*out = heartbeatResponse(ctx)
	return nil
}

func heartbeatResponse(ctx context.Context) RecordHeartbeatResponse {
	cause := context.Cause(ctx)
	switch {
	case cause == nil:
		return RecordHeartbeatResponse{}
	case stderr.Is(cause, activity.ErrActivityPaused):
		return RecordHeartbeatResponse{Paused: true}
	case stderr.Is(cause, activity.ErrActivityReset):
		return RecordHeartbeatResponse{Reset: true}
	case sdktemporal.IsCanceledError(cause):
		return RecordHeartbeatResponse{Canceled: true}
	default:
		return RecordHeartbeatResponse{Canceled: true, Error: cause.Error()}
	}
}

func (r *rpc) GetActivityNames(_ bool, out *[]string) error {
	r.plugin.mu.RLock()
	defer r.plugin.mu.RUnlock()

	if r.plugin.temporal == nil {
		return nil
	}

	*out = slices.AppendSeq(*out, maps.Keys(r.plugin.temporal.activities))

	return nil
}

func (r *rpc) GetWorkflowNames(_ bool, out *[]string) error {
	r.plugin.mu.RLock()
	defer r.plugin.mu.RUnlock()

	if r.plugin.temporal == nil {
		return nil
	}

	*out = slices.AppendSeq(*out, maps.Keys(r.plugin.temporal.workflows))

	return nil
}

func (r *rpc) GetNexusServiceNames(_ bool, out *[]string) error {
	r.plugin.mu.RLock()
	defer r.plugin.mu.RUnlock()

	if r.plugin.temporal == nil {
		return nil
	}

	*out = slices.AppendSeq(*out, maps.Keys(r.plugin.temporal.nexusServices))

	return nil
}

func (r *rpc) ReplayWorkflow(in *protoApi.ReplayRequest, out *protoApi.ReplayResponse) error {
	wfID := in.GetWorkflowExecution().GetWorkflowId()
	runID := in.GetWorkflowExecution().GetRunId()
	wfName := in.GetWorkflowType().GetName()

	r.plugin.log.Debug("replay workflow request",
		"run_id", runID,
		"workflow_id", wfID,
		"workflow_name", wfName,
	)

	if runID == "" || wfID == "" || wfName == "" {
		out.Status = &commonV1.Status{
			Code:    int32(codes.InvalidArgument),
			Message: "run_id, workflow_id or workflow_name should not be empty",
		}

		r.plugin.log.Error("replay workflow request", "error", out.Status.Message)
		return nil
	}

	hist, st := r.fetchHistory(wfID, runID)
	if st != nil {
		out.Status = st
		return nil
	}

	replayer, st := r.newReplayer(wfName)
	if st != nil {
		out.Status = st
		return nil
	}

	err := replayer.ReplayWorkflowHistory(sdklog.NewStructuredLogger(r.plugin.log), hist)
	if err != nil {
		out.Status = &commonV1.Status{
			Code:    int32(codes.FailedPrecondition),
			Message: err.Error(),
		}

		r.plugin.log.Error("replay error", "error", err)
		return nil
	}

	out.Status = &commonV1.Status{
		Code: int32(codes.OK),
	}

	r.plugin.log.Debug("replay workflow request finished successfully")

	return nil
}

func (r *rpc) DownloadWorkflowHistory(in *protoApi.ReplayRequest, out *protoApi.ReplayResponse) error {
	wfID := in.GetWorkflowExecution().GetWorkflowId()
	runID := in.GetWorkflowExecution().GetRunId()
	savePath := in.GetSavePath()

	r.plugin.log.Debug("download workflow history request",
		"run_id", runID,
		"workflow_id", wfID,
		"save_path", savePath,
	)

	if runID == "" || wfID == "" || savePath == "" {
		out.Status = &commonV1.Status{
			Code:    int32(codes.InvalidArgument),
			Message: "run_id, workflow_id or save_path should not be empty",
		}

		r.plugin.log.Error("download workflow history request", "error", out.Status.Message)
		return nil
	}

	hist, st := r.fetchHistory(wfID, runID)
	if st != nil {
		out.Status = st
		return nil
	}

	data, err := protojson.Marshal(hist)
	if err != nil {
		out.Status = &commonV1.Status{
			Code:    int32(codes.Internal),
			Message: err.Error(),
		}

		r.plugin.log.Error("history marshal error", "error", err)
		return nil
	}

	file, err := os.Create(savePath)
	if err != nil {
		out.Status = &commonV1.Status{
			Code:    int32(codes.Internal),
			Message: err.Error(),
		}

		r.plugin.log.Error("failed to create the file", "error", err)
		return nil
	}

	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if writeErr != nil {
		out.Status = &commonV1.Status{
			Code:    int32(codes.Internal),
			Message: writeErr.Error(),
		}

		r.plugin.log.Error("history write error", "error", writeErr)
		return nil
	}

	if closeErr != nil {
		out.Status = &commonV1.Status{
			Code:    int32(codes.Internal),
			Message: closeErr.Error(),
		}

		r.plugin.log.Error("failed to close the file", "error", closeErr)
		return nil
	}

	out.Status = &commonV1.Status{
		Code: int32(codes.OK),
	}

	r.plugin.log.Debug("history saved", "location", savePath)

	return nil
}

func (r *rpc) ReplayFromJSON(in *protoApi.ReplayRequest, out *protoApi.ReplayResponse) error {
	wfName := in.GetWorkflowType().GetName()
	savePath := in.GetSavePath()
	lastEventID := in.GetLastEventId()

	r.plugin.log.Debug("replay from JSON request",
		"workflow_name", wfName,
		"save_path", savePath,
		"last_event_id", lastEventID,
	)

	if wfName == "" || savePath == "" {
		out.Status = &commonV1.Status{
			Code:    int32(codes.InvalidArgument),
			Message: "workflow_name and save_path should not be empty",
		}

		r.plugin.log.Error("replay from JSON request", "error", out.Status.Message)
		return nil
	}

	replayer, st := r.newReplayer(wfName)
	if st != nil {
		out.Status = st
		return nil
	}

	switch lastEventID {
	case 0:
		err := replayer.ReplayWorkflowHistoryFromJSONFile(sdklog.NewStructuredLogger(r.plugin.log), savePath)
		if err != nil {
			out.Status = &commonV1.Status{
				Code:    int32(codes.FailedPrecondition),
				Message: err.Error(),
			}

			r.plugin.log.Error("replay from JSON request", "error", err)
			return nil
		}
	default:
		err := replayer.ReplayPartialWorkflowHistoryFromJSONFile(sdklog.NewStructuredLogger(r.plugin.log), savePath, lastEventID)
		if err != nil {
			out.Status = &commonV1.Status{
				Code:    int32(codes.FailedPrecondition),
				Message: err.Error(),
			}

			r.plugin.log.Error("replay from JSON request (partial workflow history)", "id", lastEventID, "error", err)
			return nil
		}
	}

	out.Status = &commonV1.Status{
		Code: int32(codes.OK),
	}

	r.plugin.log.Debug("replay from JSON request finished successfully")

	return nil
}

func (r *rpc) ReplayWorkflowHistory(in *protoApi.History, out *protoApi.ReplayResponse) error {
	wfName := in.GetWorkflowType().GetName()

	r.plugin.log.Debug("replay from workflow history request",
		"workflow_name", wfName,
	)

	if in.GetHistory() == nil || wfName == "" {
		out.Status = &commonV1.Status{
			Code:    int32(codes.InvalidArgument),
			Message: "workflow_name and/or history should not be empty",
		}

		r.plugin.log.Error("workflow_name and/or history should not be empty")
		return nil
	}

	replayer, st := r.newReplayer(wfName)
	if st != nil {
		out.Status = st
		return nil
	}

	err := replayer.ReplayWorkflowHistory(sdklog.NewStructuredLogger(r.plugin.log), in.GetHistory())
	if err != nil {
		out.Status = &commonV1.Status{
			Code:    int32(codes.FailedPrecondition),
			Message: err.Error(),
		}

		r.plugin.log.Error("replay workflow history", "error", err)
		return nil
	}

	out.Status = &commonV1.Status{
		Code: int32(codes.OK),
	}

	r.plugin.log.Debug("replay workflow history request finished successfully")

	return nil
}

func (r *rpc) fetchHistory(workflowID, runID string) (*history.History, *commonV1.Status) {
	r.plugin.mu.RLock()
	var tc tclient.Client
	if r.plugin.temporal != nil {
		tc = r.plugin.temporal.client
	}
	r.plugin.mu.RUnlock()

	if tc == nil {
		return nil, &commonV1.Status{
			Code:    int32(codes.Internal),
			Message: "temporal client is not initialized",
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	iter := tc.GetWorkflowHistory(ctx, workflowID, runID, false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)

	var hist history.History
	for iter.HasNext() {
		event, err := iter.Next()
		if err != nil {
			r.plugin.log.Error("history iteration error", "error", err)
			return nil, &commonV1.Status{
				Code:    int32(codes.Internal),
				Message: err.Error(),
			}
		}

		hist.Events = append(hist.Events, event)
	}

	return &hist, nil
}

// newReplayer returns a replayer configured with the plugin data converter, interceptors,
// external storage, and workflow definition registered under name.
func (r *rpc) newReplayer(name string) (worker.WorkflowReplayer, *commonV1.Status) {
	wfDef := r.plugin.getWfDef()
	if wfDef == nil {
		return nil, &commonV1.Status{
			Code:    int32(codes.Internal),
			Message: "workflow definition is not initialized, retry in a second",
		}
	}

	var (
		dc           converter.DataConverter
		extStorage   converter.ExternalStorage
		interceptors []sdkinterceptor.WorkerInterceptor
		resolveErr   error
	)

	r.plugin.mu.RLock()
	if r.plugin.temporal != nil {
		dc = r.plugin.temporal.dataConverter
		extStorage = r.plugin.temporal.externalStorage
		var enabledInterceptors []string
		if r.plugin.config != nil {
			enabledInterceptors = r.plugin.config.Interceptors
		}
		interceptors, resolveErr = aggregatedpool.ResolveInterceptors(r.plugin.temporal.interceptors, enabledInterceptors)
	}
	r.plugin.mu.RUnlock()

	if resolveErr != nil {
		return nil, &commonV1.Status{
			Code:    int32(codes.Internal),
			Message: resolveErr.Error(),
		}
	}

	replayer, err := worker.NewWorkflowReplayerWithOptions(worker.WorkflowReplayerOptions{
		DataConverter:   dc,
		Interceptors:    interceptors,
		ExternalStorage: extStorage,
	})
	if err != nil {
		return nil, &commonV1.Status{
			Code:    int32(codes.Internal),
			Message: err.Error(),
		}
	}

	replayer.RegisterWorkflowWithOptions(wfDef, workflow.RegisterOptions{Name: name})
	return replayer, nil
}

func (r *rpc) UpdateAPIKey(in *string, out *bool) error {
	if in != nil && *in != "" {
		r.plugin.apiKey.Store(in)
		*out = true
		return nil
	}

	*out = false
	return nil
}

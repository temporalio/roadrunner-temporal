package internal

import (
	"bytes"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strconv"
	"strings"
	"time"

	"github.com/roadrunner-server/errors"
	commonpb "go.temporal.io/api/common/v1"
	failure "go.temporal.io/api/failure/v1"
	"go.temporal.io/sdk/activity"
	bindings "go.temporal.io/sdk/internalbindings"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	getWorkerInfoCommand = "GetWorkerInfo"

	invokeActivityCommand      = "InvokeActivity"
	invokeLocalActivityCommand = "InvokeLocalActivity"
	startWorkflowCommand       = "StartWorkflow"
	invokeSignalCommand        = "InvokeSignal"
	invokeQueryCommand         = "InvokeQuery"
	invokeUpdateCommand        = "InvokeUpdate"
	destroyWorkflowCommand     = "DestroyWorkflow"
	cancelWorkflowCommand      = "CancelWorkflow"
	getStackTraceCommand       = "StackTrace"

	executeActivityCommand           = "ExecuteActivity"
	executeLocalActivityCommand      = "ExecuteLocalActivity"
	executeChildWorkflowCommand      = "ExecuteChildWorkflow"
	getChildWorkflowExecutionCommand = "GetChildWorkflowExecution"

	newTimerCommand                            = "NewTimer"
	sideEffectCommand                          = "SideEffect"
	getVersionCommand                          = "GetVersion"
	completeWorkflowCommand                    = "CompleteWorkflow"
	completeUpdateCommand                      = "UpdateCompleted"
	validateUpdateCommand                      = "UpdateValidated"
	continueAsNewCommand                       = "ContinueAsNew"
	upsertWorkflowSearchAttributesCommand      = "UpsertWorkflowSearchAttributes"
	upsertWorkflowTypedSearchAttributesCommand = "UpsertWorkflowTypedSearchAttributes"
	upsertMemo                                 = "UpsertMemo"

	signalExternalWorkflowCommand = "SignalExternalWorkflow"
	cancelExternalWorkflowCommand = "CancelExternalWorkflow"

	undefinedResponse = "UndefinedResponse"

	cancelCommand = "Cancel"
	panicCommand  = "Panic"

	// Handler-side Nexus commands sent from Go to PHP.
	invokeNexusOperationCommand = "InvokeNexusOperation"
	cancelNexusOperationCommand = "CancelNexusOperation"

	// Caller-side Nexus commands sent from PHP to Go.
	executeNexusOperationCommand    = "ExecuteNexusOperation"
	getNexusOperationStartedCommand = "GetNexusOperationStarted"

	// Handler-side Nexus reply command sent from PHP to Go.
	nexusOperationStartedCommand = "NexusOperationStarted"
)

type TypedSearchAttributeType string

const (
	BoolType        TypedSearchAttributeType = "bool"
	FloatType       TypedSearchAttributeType = "float64"
	IntType         TypedSearchAttributeType = "int64"
	KeywordType     TypedSearchAttributeType = "keyword"
	KeywordListType TypedSearchAttributeType = "keyword_list"
	StringType      TypedSearchAttributeType = "string"
	DatetimeType    TypedSearchAttributeType = "datetime"
)

type TypedSearchAttributeOperation string

const (
	TypedSearchAttributeOperationUnset TypedSearchAttributeOperation = "unset"
)

// Context provides metadata for a message batch. It can be empty for server-level commands.
type Context struct {
	// TaskQueue associates the message batch with a task queue on the worker.
	TaskQueue string `json:"taskQueue,omitempty"`
	// TickTime associates the current or historical time with the message batch.
	TickTime string `json:"tickTime,omitempty"`
	// Replay reports whether the current message batch is replaying history.
	Replay bool `json:"replay,omitzero"`
	// HistoryLen is the current workflow history event count.
	HistoryLen int `json:"history_length,omitzero"`
	// HistorySize is the current byte size of workflow history.
	HistorySize int `json:"history_size,omitzero"`
	// RrID is the RoadRunner workflow process identifier.
	RrID string `json:"rr_id"`
	// ContinueAsNewSuggested reports whether the server suggests Continue-As-New.
	ContinueAsNewSuggested bool `json:"continue_as_new_suggested"`
}

// Message exchanges commands, responses, and failures with underlying workers.
type Message struct {
	// ID identifies the command, response, or failure.
	ID                uint64
	WorkflowWorkerPID int
	// Command holds the unmarshaled command value.
	Command any
	// Failure holds the failure associated with ID.
	Failure *failure.Failure
	// Payloads holds message payloads in binary format.
	Payloads *commonpb.Payloads
	// Header holds Temporal headers for the message.
	Header *commonpb.Header
}

// IsCommand returns true if the message carries a command.
func (msg *Message) IsCommand() bool {
	return msg.Command != nil
}

// UndefinedResponse returns true if the message carries an UndefinedResponse command.
func (msg *Message) UndefinedResponse() bool {
	_, ok := msg.Command.(*UndefinedResponse)
	return ok
}

// GetWorkerInfo requests worker metadata.
type GetWorkerInfo struct {
	RRVersion string `json:"rr_version"`
	WWPID     int    `json:"ww_pid"`
}

// InvokeActivity invokes an activity on a worker.
type InvokeActivity struct {
	// Name is the activity type name.
	Name string `json:"name"`

	// Info contains the activity execution context.
	Info activity.Info `json:"info"`

	// HeartbeatDetails is the number of trailing payloads containing heartbeat details.
	HeartbeatDetails int `json:"heartbeatDetails,omitzero"`
}

// InvokeLocalActivity invokes a local activity on a worker.
type InvokeLocalActivity struct {
	// Name is the local activity type name.
	Name string `json:"name"`

	// Info contains the local activity execution context.
	Info activity.Info `json:"info"`
}

// StartWorkflow starts a workflow on a worker.
type StartWorkflow struct {
	// Info defines the workflow context.
	Info *workflow.Info `json:"info"`
	// LastCompletion is the number of trailing payloads containing last completion results.
	LastCompletion int `json:"lastCompletion,omitzero"`
	// SearchAttributes holds typed search attributes for the workflow.
	SearchAttributes map[string]*TypedSearchAttribute `json:"search_attributes,omitempty"`
}

// InvokeSignal delivers a signal to a workflow.
type InvokeSignal struct {
	// RunID is the workflow run ID.
	RunID string `json:"runId"`

	// Name is the signal name.
	Name string `json:"name"`
}

// InvokeQuery invokes a query on a workflow.
type InvokeQuery struct {
	// RunID is the workflow run ID.
	RunID string `json:"runId"`
	// Name is the query name.
	Name string `json:"name"`
}

// InvokeUpdate invokes an update handler on a workflow.
type InvokeUpdate struct {
	// UpdateID is the workflow update ID.
	UpdateID string `json:"updateId"`
	// RunID is the workflow run ID.
	RunID string `json:"runId"`
	// Name is the update handler name.
	Name string `json:"name"`
	// Type is the update request type.
	Type string `json:"type"`
	// Replay reports whether the workflow task is replaying history.
	Replay bool `json:"replay,omitzero"`
}

// CancelWorkflow requests graceful cancellation of a workflow.
type CancelWorkflow struct {
	// RunID is the workflow run ID.
	RunID string `json:"runId"`
	Cause string `json:"cause,omitempty"`
}

// DestroyWorkflow removes a workflow from worker memory.
type DestroyWorkflow struct {
	// RunID is the workflow run ID.
	RunID string `json:"runId"`
}

// GetStackTrace requests the current stack trace of a workflow.
type GetStackTrace struct {
	// RunID is the workflow run ID.
	RunID string `json:"runId"`
}

// ExecuteActivity schedules an activity from a workflow worker.
type ExecuteActivity struct {
	// Name is the activity type name.
	Name string `json:"name"`
	// Options holds activity scheduling options.
	Options bindings.ExecuteActivityOptions `json:"options"`
}

// ExecuteLocalActivityOptions holds local activity options decoded from JSON before conversion to Temporal SDK options.
type ExecuteLocalActivityOptions struct {
	ScheduleToCloseTimeout time.Duration
	StartToCloseTimeout    time.Duration
	RetryPolicy            *commonpb.RetryPolicy
	Summary                string
}

// ExecuteLocalActivity schedules a local activity from a workflow worker.
type ExecuteLocalActivity struct {
	// Name is the local activity type name.
	Name string `json:"name"`
	// Options holds local activity execution options.
	Options ExecuteLocalActivityOptions `json:"options"`
}

// ExecuteChildWorkflow starts a child workflow from a workflow worker.
type ExecuteChildWorkflow struct {
	// Name is the child workflow type name.
	Name string `json:"name"`
	// Options holds child workflow execution options.
	Options bindings.WorkflowOptions `json:"options"`
}

// GetChildWorkflowExecution waits for the WorkflowID and RunID of a child workflow.
type GetChildWorkflowExecution struct {
	// ID is the message ID of the ExecuteChildWorkflow command.
	ID uint64 `json:"id"`
}

// UpsertMemo updates workflow memo entries.
type UpsertMemo struct {
	// Memo holds memo keys and values to update.
	Memo map[string]any `json:"memo"`
}

// NewTimer starts a workflow timer.
type NewTimer struct {
	// Milliseconds is the timer duration in milliseconds.
	Milliseconds int64 `json:"ms"`
	// Summary is a single-line description shown in the UI and CLI.
	Summary string `json:"summary"`
}

// SideEffect records a side effect in workflow history.
type SideEffect struct {
	Summary string `json:"summary"`
}

// GetVersion requests a version marker.
type GetVersion struct {
	ChangeID     string `json:"changeID"`
	MinSupported int    `json:"minSupported"`
	MaxSupported int    `json:"maxSupported"`
}

// CompleteWorkflow completes a workflow execution with payloads or a failure.
type CompleteWorkflow struct{}

// UpdateCompleted reports update execution completion.
type UpdateCompleted struct {
	ID string `json:"id"`
}

// UpdateValidated reports update validation completion.
type UpdateValidated struct {
	ID string `json:"id"`
}

// ContinueAsNew restarts a workflow as a new execution.
type ContinueAsNew struct {
	// Name is the workflow type name for the new execution.
	Name string `json:"name"`

	// Options holds options for the new workflow execution.
	Options struct {
		TaskQueueName       string
		WorkflowRunTimeout  time.Duration
		WorkflowTaskTimeout time.Duration
	} `json:"options"`
}

// UpsertWorkflowSearchAttributes upserts untyped workflow search attributes.
type UpsertWorkflowSearchAttributes struct {
	SearchAttributes map[string]any `json:"searchAttributes"`
}

// TypedSearchAttribute represents one typed search attribute entry on the wire.
type TypedSearchAttribute struct {
	Type      TypedSearchAttributeType      `json:"type"`
	Operation TypedSearchAttributeOperation `json:"operation,omitempty"`
	Value     any                           `json:"value"`
}

// UnmarshalJSON decodes IntType values directly into int64 so values above 2^53 keep exact precision.
func (a *TypedSearchAttribute) UnmarshalJSON(data []byte) error {
	var raw struct {
		Type      TypedSearchAttributeType      `json:"type"`
		Operation TypedSearchAttributeOperation `json:"operation,omitempty"`
		Value     jsontext.Value                `json:"value"`
	}
	opts := jsonv1.DefaultOptionsV1()
	if err := json.Unmarshal(data, &raw, opts); err != nil {
		return err
	}

	a.Type = raw.Type
	a.Operation = raw.Operation
	a.Value = nil

	trimmed := bytes.TrimSpace(raw.Value)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}

	if raw.Type == IntType {
		var i int64
		if err := json.Unmarshal(trimmed, &i, opts); err == nil {
			a.Value = i
			return nil
		}

		var s string
		if err := json.Unmarshal(trimmed, &s, opts); err == nil {
			if parsed, parseErr := strconv.ParseInt(s, 10, 64); parseErr == nil {
				a.Value = parsed
				return nil
			}
			a.Value = s
			return nil
		}
	}

	var v any
	if err := json.Unmarshal(trimmed, &v, opts); err != nil {
		return err
	}
	a.Value = v

	return nil
}

// UpsertWorkflowTypedSearchAttributes upserts typed workflow search attributes.
type UpsertWorkflowTypedSearchAttributes struct {
	SearchAttributes map[string]*TypedSearchAttribute `json:"search_attributes"`
}

// SignalExternalWorkflow sends a signal to an external workflow.
type SignalExternalWorkflow struct {
	Namespace         string `json:"namespace"`
	WorkflowID        string `json:"workflowID"`
	RunID             string `json:"runID"`
	Signal            string `json:"signal"`
	ChildWorkflowOnly bool   `json:"childWorkflowOnly"`
}

// CancelExternalWorkflow cancels an external workflow.
type CancelExternalWorkflow struct {
	Namespace  string `json:"namespace"`
	WorkflowID string `json:"workflowID"`
	RunID      string `json:"runID"`
	Reason     string `json:"reason,omitempty"`
}

// UndefinedResponse signals that the workflow worker received an unexpected response.
type UndefinedResponse struct {
	Message string `json:"message"`
}

// Cancel cancels one or more pending workflow commands.
type Cancel struct {
	// CommandIDs lists command IDs to cancel.
	CommandIDs []uint64 `json:"ids"`
}

// Panic triggers a panic in the workflow task.
type Panic struct{}

// NexusLink is the JSON wire format for nexus.Link.
type NexusLink struct {
	URL  string `json:"url"`
	Type string `json:"type"`
}

// InvokeNexusOperation starts a Nexus operation on a PHP worker.
type InvokeNexusOperation struct {
	Service         string            `json:"service"`
	Operation       string            `json:"operation"`
	Namespace       string            `json:"namespace,omitempty"`
	TaskQueue       string            `json:"taskQueue,omitempty"`
	Endpoint        string            `json:"endpoint,omitempty"`
	RequestID       string            `json:"requestId"`
	Callback        string            `json:"callback,omitempty"`
	CallbackHeaders map[string]string `json:"callbackHeaders,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	Links           []NexusLink       `json:"links,omitempty"`
}

// CancelNexusOperation cancels an async Nexus operation on a PHP worker.
type CancelNexusOperation struct {
	Service        string `json:"service"`
	Operation      string `json:"operation"`
	Namespace      string `json:"namespace,omitempty"`
	TaskQueue      string `json:"taskQueue,omitempty"`
	Endpoint       string `json:"endpoint,omitempty"`
	OperationToken string `json:"operationToken"`
	// Headers holds HTTP headers from the caller cancel request.
	Headers map[string]string `json:"headers,omitempty"`
}

// NexusOperationStarted carries a successful handler reply from PHP.
// Sync replies set Async to false and put the result in Message.Payloads.
// Async replies set Async to true and put the operation token in Token.
type NexusOperationStarted struct {
	Async bool        `json:"async"`
	Token string      `json:"token,omitempty"`
	Links []NexusLink `json:"links,omitempty"`
}

// NexusOperationOptions holds workflow options for ExecuteNexusOperation.
type NexusOperationOptions struct {
	// ScheduleToCloseTimeout uses nanoseconds to match PHP DateIntervalType encoding.
	ScheduleToCloseTimeout time.Duration `json:"scheduleToCloseTimeout,omitzero"`
	// ScheduleToStartTimeout limits wait time before a handler starts the operation. Requires Temporal Server 1.31.0 or later.
	ScheduleToStartTimeout time.Duration `json:"scheduleToStartTimeout,omitzero"`
	// StartToCloseTimeout limits run time for an async operation after start. Requires Temporal Server 1.31.0 or later.
	StartToCloseTimeout time.Duration `json:"startToCloseTimeout,omitzero"`
	// CancellationType: 0=Unspecified, 1=Abandon, 2=TryCancel, 3=WaitRequested, 4=WaitCompleted.
	CancellationType int `json:"cancellationType,omitzero"`
	// Summary sets a single-line description in command user metadata.
	Summary string `json:"summary,omitempty"`
}

// NexusStartEnvelope is the response payload for GetNexusOperationStarted.
type NexusStartEnvelope struct {
	Async bool   `json:"async"`
	Token string `json:"token,omitempty"`
}

// GetNexusOperationStarted waits for the start result of a caller-side Nexus operation.
type GetNexusOperationStarted struct {
	ID uint64 `json:"id"`
}

// ExecuteNexusOperation starts a Nexus operation from a PHP workflow.
type ExecuteNexusOperation struct {
	Endpoint     string                `json:"endpoint"`
	Service      string                `json:"service"`
	Operation    string                `json:"operation"`
	Options      NexusOperationOptions `json:"options,omitzero"`
	NexusHeaders map[string]string     `json:"nexusHeaders,omitempty"`
}

// NexusOperationParams validates endpoint, service, and operation names and builds ExecuteNexusOperationParams.
func (cmd ExecuteNexusOperation) NexusOperationParams(payloads *commonpb.Payloads) (bindings.ExecuteNexusOperationParams, error) {
	const op = errors.Op("nexus_operation_params")
	const reservedPrefix = "__temporal_"

	if cmd.Endpoint == "" {
		return bindings.ExecuteNexusOperationParams{}, errors.E(op, errors.Str("nexus endpoint must not be empty"))
	}
	if cmd.Service == "" {
		return bindings.ExecuteNexusOperationParams{}, errors.E(op, errors.Str("nexus service must not be empty"))
	}
	if cmd.Operation == "" {
		return bindings.ExecuteNexusOperationParams{}, errors.E(op, errors.Str("nexus operation must not be empty"))
	}
	if strings.HasPrefix(cmd.Endpoint, reservedPrefix) {
		return bindings.ExecuteNexusOperationParams{}, errors.E(op, errors.Str("nexus endpoint cannot use reserved __temporal_ prefix"))
	}
	if strings.HasPrefix(cmd.Service, reservedPrefix) {
		return bindings.ExecuteNexusOperationParams{}, errors.E(op, errors.Str("nexus service cannot use reserved __temporal_ prefix"))
	}

	var input *commonpb.Payload
	if pls := payloads.GetPayloads(); len(pls) > 0 {
		input = pls[0]
	}

	client := bindings.NewNexusClient(cmd.Endpoint, cmd.Service)
	options := workflow.NexusOperationOptions{
		ScheduleToCloseTimeout: cmd.Options.ScheduleToCloseTimeout,
		ScheduleToStartTimeout: cmd.Options.ScheduleToStartTimeout,
		StartToCloseTimeout:    cmd.Options.StartToCloseTimeout,
		CancellationType:       workflow.NexusOperationCancellationType(cmd.Options.CancellationType),
		Summary:                cmd.Options.Summary,
	}

	return bindings.NewExecuteNexusOperationParams(client, cmd.Operation, input, options, cmd.NexusHeaders), nil
}

// ActivityParams maps an ExecuteActivity command to Temporal SDK activity parameters.
func (cmd ExecuteActivity) ActivityParams(env bindings.WorkflowEnvironment, payloads *commonpb.Payloads, header *commonpb.Header) bindings.ExecuteActivityParams {
	params := bindings.ExecuteActivityParams{
		ExecuteActivityOptions: cmd.Options,
		ActivityType:           bindings.ActivityType{Name: cmd.Name},
		Input:                  payloads,
		Header:                 header,
	}

	if params.TaskQueueName == "" {
		params.TaskQueueName = env.WorkflowInfo().TaskQueueName
	}

	return params
}

// LocalActivityParams maps an ExecuteLocalActivity command to Temporal SDK local activity parameters.
func (cmd ExecuteLocalActivity) LocalActivityParams(env bindings.WorkflowEnvironment, fn any, payloads *commonpb.Payloads, header *commonpb.Header) bindings.ExecuteLocalActivityParams {
	switch {
	case cmd.Options.StartToCloseTimeout == 0 && cmd.Options.ScheduleToCloseTimeout == 0:
		cmd.Options.StartToCloseTimeout = time.Minute
		cmd.Options.ScheduleToCloseTimeout = time.Minute
	case cmd.Options.StartToCloseTimeout == 0:
		cmd.Options.StartToCloseTimeout = cmd.Options.ScheduleToCloseTimeout
	case cmd.Options.ScheduleToCloseTimeout == 0:
		cmd.Options.ScheduleToCloseTimeout = cmd.Options.StartToCloseTimeout
	}

	var rp *temporal.RetryPolicy
	if cmd.Options.RetryPolicy != nil {
		rp = &temporal.RetryPolicy{
			InitialInterval:        cmd.Options.RetryPolicy.InitialInterval.AsDuration(),
			BackoffCoefficient:     cmd.Options.RetryPolicy.BackoffCoefficient,
			MaximumInterval:        cmd.Options.RetryPolicy.MaximumInterval.AsDuration(),
			MaximumAttempts:        cmd.Options.RetryPolicy.MaximumAttempts,
			NonRetryableErrorTypes: cmd.Options.RetryPolicy.NonRetryableErrorTypes,
		}
	}

	return bindings.ExecuteLocalActivityParams{
		ScheduleToCloseTimeout: cmd.Options.ScheduleToCloseTimeout,
		StartToCloseTimeout:    cmd.Options.StartToCloseTimeout,
		RetryPolicy:            rp,
		Summary:                cmd.Options.Summary,
		Attempt:                1,
		ActivityFn:             fn,
		ActivityType:           cmd.Name,
		InputArgs:              []any{header, payloads},
		WorkflowInfo:           env.WorkflowInfo(),
		DataConverter:          env.GetDataConverter(),
		FailureConverter:       env.GetFailureConverter(),
		ScheduledTime:          env.Now(),
		Header:                 header,
	}
}

// WorkflowParams maps an ExecuteChildWorkflow command to Temporal SDK workflow parameters.
func (cmd ExecuteChildWorkflow) WorkflowParams(env bindings.WorkflowEnvironment, payloads *commonpb.Payloads, header *commonpb.Header) bindings.ExecuteWorkflowParams {
	params := bindings.ExecuteWorkflowParams{
		WorkflowOptions: cmd.Options,
		WorkflowType:    &bindings.WorkflowType{Name: cmd.Name},
		Input:           payloads,
		Header:          header,
	}

	if params.TaskQueueName == "" {
		params.TaskQueueName = env.WorkflowInfo().TaskQueueName
	}

	return params
}

// ToDuration converts a timer command duration to time.Duration.
func (cmd NewTimer) ToDuration() time.Duration {
	return time.Millisecond * time.Duration(cmd.Milliseconds)
}

// CommandName returns the wire command name for outbound commands sent to PHP workers.
func CommandName(cmd any) (string, error) {
	const op = errors.Op("command_name")
	switch cmd.(type) {
	case GetWorkerInfo, *GetWorkerInfo:
		return getWorkerInfoCommand, nil
	case StartWorkflow, *StartWorkflow:
		return startWorkflowCommand, nil
	case InvokeSignal, *InvokeSignal:
		return invokeSignalCommand, nil
	case InvokeQuery, *InvokeQuery:
		return invokeQueryCommand, nil
	case DestroyWorkflow, *DestroyWorkflow:
		return destroyWorkflowCommand, nil
	case CancelWorkflow, *CancelWorkflow:
		return cancelWorkflowCommand, nil
	case GetStackTrace, *GetStackTrace:
		return getStackTraceCommand, nil
	case InvokeActivity, *InvokeActivity:
		return invokeActivityCommand, nil
	case InvokeLocalActivity, *InvokeLocalActivity:
		return invokeLocalActivityCommand, nil
	case InvokeUpdate, *InvokeUpdate:
		return invokeUpdateCommand, nil
	case InvokeNexusOperation, *InvokeNexusOperation:
		return invokeNexusOperationCommand, nil
	case CancelNexusOperation, *CancelNexusOperation:
		return cancelNexusOperationCommand, nil
	default:
		return "", errors.E(op, errors.Errorf("undefined command type: %T", cmd))
	}
}

// InitCommand allocates the Go command struct for an inbound command sent from a PHP worker.
func InitCommand(name string) (any, error) {
	const op = errors.Op("init_command")
	switch name {
	case executeActivityCommand:
		return &ExecuteActivity{}, nil

	case executeLocalActivityCommand:
		return &ExecuteLocalActivity{}, nil

	case executeChildWorkflowCommand:
		return &ExecuteChildWorkflow{}, nil

	case getChildWorkflowExecutionCommand:
		return &GetChildWorkflowExecution{}, nil

	case newTimerCommand:
		return &NewTimer{}, nil

	case getVersionCommand:
		return &GetVersion{}, nil

	case sideEffectCommand:
		return &SideEffect{}, nil

	case completeWorkflowCommand:
		return &CompleteWorkflow{}, nil

	case completeUpdateCommand:
		return &UpdateCompleted{}, nil

	case validateUpdateCommand:
		return &UpdateValidated{}, nil

	case continueAsNewCommand:
		return &ContinueAsNew{}, nil

	case upsertWorkflowSearchAttributesCommand:
		return &UpsertWorkflowSearchAttributes{}, nil

	case upsertWorkflowTypedSearchAttributesCommand:
		return &UpsertWorkflowTypedSearchAttributes{}, nil

	case upsertMemo:
		return &UpsertMemo{}, nil

	case signalExternalWorkflowCommand:
		return &SignalExternalWorkflow{}, nil

	case cancelExternalWorkflowCommand:
		return &CancelExternalWorkflow{}, nil

	case cancelCommand:
		return &Cancel{}, nil

	case panicCommand:
		return &Panic{}, nil

	case undefinedResponse:
		return &UndefinedResponse{}, nil

	case executeNexusOperationCommand:
		return &ExecuteNexusOperation{}, nil

	case getNexusOperationStartedCommand:
		return &GetNexusOperationStarted{}, nil

	case nexusOperationStartedCommand:
		return &NexusOperationStarted{}, nil

	default:
		return nil, errors.E(op, errors.Errorf("undefined command name: %s, possible outdated RoadRunner version", name))
	}
}

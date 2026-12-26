package internal

import (
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
	bindings "go.temporal.io/sdk/internalbindings"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/types/known/durationpb"
)

type stubWorkflowEnvironment struct {
	bindings.WorkflowEnvironment

	now              time.Time
	info             *workflow.Info
	dataConverter    converter.DataConverter
	failureConverter converter.FailureConverter
}

func (e *stubWorkflowEnvironment) Now() time.Time               { return e.now }
func (e *stubWorkflowEnvironment) WorkflowInfo() *workflow.Info { return e.info }
func (e *stubWorkflowEnvironment) GetDataConverter() converter.DataConverter {
	return e.dataConverter
}
func (e *stubWorkflowEnvironment) GetFailureConverter() converter.FailureConverter {
	return e.failureConverter
}

func TestLocalActivityParams_FirstAttempt(t *testing.T) {
	now := time.Date(2026, time.December, 17, 15, 0, 0, 0, time.UTC)
	env := &stubWorkflowEnvironment{now: now}
	params := ExecuteLocalActivity{}.LocalActivityParams(env, nil, nil, nil)
	require.Equal(t, int32(1), params.Attempt)
	require.Equal(t, now, params.ScheduledTime)
}

func TestLocalActivityParams_FailureConverterDoesNotPanic(t *testing.T) {
	env := &stubWorkflowEnvironment{
		info:             &workflow.Info{TaskQueueName: "tq"},
		dataConverter:    converter.GetDefaultDataConverter(),
		failureConverter: temporal.GetDefaultFailureConverter(),
	}
	params := ExecuteLocalActivity{Name: "X"}.LocalActivityParams(
		env, func() {}, &commonpb.Payloads{}, &commonpb.Header{},
	)

	require.NotPanics(t, func() {
		_ = params.FailureConverter.ErrorToFailure(errors.New("boom"))
	})
}

func TestLocalActivityParams_Timeouts(t *testing.T) {
	tests := []struct {
		name               string
		startToClose       time.Duration
		scheduleToClose    time.Duration
		wantStartToClose   time.Duration
		wantScheduleToClos time.Duration
	}{
		{
			name:               "both zero default to one minute",
			wantStartToClose:   time.Minute,
			wantScheduleToClos: time.Minute,
		},
		{
			name:               "only start to close above one minute",
			startToClose:       5 * time.Minute,
			wantStartToClose:   5 * time.Minute,
			wantScheduleToClos: 5 * time.Minute,
		},
		{
			name:               "only schedule to close above one minute",
			scheduleToClose:    5 * time.Minute,
			wantStartToClose:   5 * time.Minute,
			wantScheduleToClos: 5 * time.Minute,
		},
		{
			name:               "only start to close below one minute",
			startToClose:       10 * time.Second,
			wantStartToClose:   10 * time.Second,
			wantScheduleToClos: 10 * time.Second,
		},
		{
			name:               "both set stay unchanged",
			startToClose:       30 * time.Second,
			scheduleToClose:    3 * time.Minute,
			wantStartToClose:   30 * time.Second,
			wantScheduleToClos: 3 * time.Minute,
		},
	}

	env := &stubWorkflowEnvironment{info: &workflow.Info{TaskQueueName: "tq"}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := ExecuteLocalActivity{
				Name: "LA",
				Options: ExecuteLocalActivityOptions{
					StartToCloseTimeout:    tt.startToClose,
					ScheduleToCloseTimeout: tt.scheduleToClose,
					Summary:                "summary",
					RetryPolicy: &commonpb.RetryPolicy{
						InitialInterval:        durationpb.New(2 * time.Second),
						BackoffCoefficient:     2.0,
						MaximumInterval:        durationpb.New(10 * time.Second),
						MaximumAttempts:        4,
						NonRetryableErrorTypes: []string{"Fatal"},
					},
				},
			}

			params := cmd.LocalActivityParams(env, nil, nil, nil)
			require.Equal(t, tt.wantStartToClose, params.StartToCloseTimeout)
			require.Equal(t, tt.wantScheduleToClos, params.ScheduleToCloseTimeout)
			require.Equal(t, "summary", params.Summary)
			require.NotNil(t, params.RetryPolicy)
			require.Equal(t, 2*time.Second, params.RetryPolicy.InitialInterval)
			require.Equal(t, 10*time.Second, params.RetryPolicy.MaximumInterval)
			require.Equal(t, int32(4), params.RetryPolicy.MaximumAttempts)
		})
	}
}

func TestNexusOperationParams_Validation(t *testing.T) {
	tests := []struct {
		name    string
		cmd     ExecuteNexusOperation
		wantErr string
	}{
		{
			name:    "empty endpoint",
			cmd:     ExecuteNexusOperation{Service: "svc", Operation: "op"},
			wantErr: "endpoint",
		},
		{
			name:    "empty service",
			cmd:     ExecuteNexusOperation{Endpoint: "ep", Operation: "op"},
			wantErr: "service",
		},
		{
			name:    "empty operation",
			cmd:     ExecuteNexusOperation{Endpoint: "ep", Service: "svc"},
			wantErr: "operation",
		},
		{
			name:    "reserved endpoint prefix",
			cmd:     ExecuteNexusOperation{Endpoint: "__temporal_ep", Service: "svc", Operation: "op"},
			wantErr: "__temporal_",
		},
		{
			name:    "reserved service prefix",
			cmd:     ExecuteNexusOperation{Endpoint: "ep", Service: "__temporal_svc", Operation: "op"},
			wantErr: "__temporal_",
		},
		{
			name: "valid command",
			cmd:  ExecuteNexusOperation{Endpoint: "ep", Service: "svc", Operation: "op"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.cmd.NexusOperationParams(nil)
			if tt.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCommandName_FormatsTypeOnUnknown(t *testing.T) {
	_, err := CommandName(ExecuteNexusOperation{Endpoint: "secret-ep", Service: "secret-svc"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "internal.ExecuteNexusOperation")
	require.NotContains(t, err.Error(), "secret-ep")
}

func TestInitCommand_RejectsOutboundOnlyCommands(t *testing.T) {
	outbound := []string{
		"GetWorkerInfo",
		"StartWorkflow",
		"InvokeSignal",
		"InvokeQuery",
		"DestroyWorkflow",
		"CancelWorkflow",
		"StackTrace",
		"InvokeActivity",
		"InvokeLocalActivity",
		"InvokeUpdate",
		"InvokeNexusOperation",
		"CancelNexusOperation",
	}

	for _, name := range outbound {
		t.Run(name, func(t *testing.T) {
			cmd, err := InitCommand(name)
			require.Error(t, err)
			require.Nil(t, cmd)
		})
	}
}

func TestInitCommand_AcceptsAllInboundCommands(t *testing.T) {
	inbound := []struct {
		name     string
		wantType reflect.Type
	}{
		{"ExecuteActivity", reflect.TypeFor[*ExecuteActivity]()},
		{"ExecuteLocalActivity", reflect.TypeFor[*ExecuteLocalActivity]()},
		{"ExecuteChildWorkflow", reflect.TypeFor[*ExecuteChildWorkflow]()},
		{"GetChildWorkflowExecution", reflect.TypeFor[*GetChildWorkflowExecution]()},
		{"NewTimer", reflect.TypeFor[*NewTimer]()},
		{"GetVersion", reflect.TypeFor[*GetVersion]()},
		{"SideEffect", reflect.TypeFor[*SideEffect]()},
		{"CompleteWorkflow", reflect.TypeFor[*CompleteWorkflow]()},
		{"UpdateCompleted", reflect.TypeFor[*UpdateCompleted]()},
		{"UpdateValidated", reflect.TypeFor[*UpdateValidated]()},
		{"ContinueAsNew", reflect.TypeFor[*ContinueAsNew]()},
		{"UpsertWorkflowSearchAttributes", reflect.TypeFor[*UpsertWorkflowSearchAttributes]()},
		{"UpsertWorkflowTypedSearchAttributes", reflect.TypeFor[*UpsertWorkflowTypedSearchAttributes]()},
		{"UpsertMemo", reflect.TypeFor[*UpsertMemo]()},
		{"SignalExternalWorkflow", reflect.TypeFor[*SignalExternalWorkflow]()},
		{"CancelExternalWorkflow", reflect.TypeFor[*CancelExternalWorkflow]()},
		{"Cancel", reflect.TypeFor[*Cancel]()},
		{"Panic", reflect.TypeFor[*Panic]()},
		{"UndefinedResponse", reflect.TypeFor[*UndefinedResponse]()},
		{"ExecuteNexusOperation", reflect.TypeFor[*ExecuteNexusOperation]()},
		{"GetNexusOperationStarted", reflect.TypeFor[*GetNexusOperationStarted]()},
		{"NexusOperationStarted", reflect.TypeFor[*NexusOperationStarted]()},
	}

	for _, tt := range inbound {
		t.Run(tt.name, func(t *testing.T) {
			cmd, err := InitCommand(tt.name)
			require.NoError(t, err)
			require.Equal(t, tt.wantType, reflect.TypeOf(cmd))
		})
	}
}

func TestNewTimer_MillisecondsIsInt64(t *testing.T) {
	field, ok := reflect.TypeFor[NewTimer]().FieldByName("Milliseconds")
	require.True(t, ok)
	require.Equal(t, reflect.Int64, field.Type.Kind())

	timer := NewTimer{Milliseconds: 3_000_000_000}
	require.Equal(t, 3_000_000_000*time.Millisecond, timer.ToDuration())
}

func TestTypedSearchAttribute_UnmarshalJSON(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want TypedSearchAttribute
	}{
		{
			name: "int64 above 2^53 keeps exact precision",
			raw:  `{"type":"int64","operation":"set","value":9007199254740993}`,
			want: TypedSearchAttribute{
				Type:      IntType,
				Operation: "set",
				Value:     int64(9007199254740993),
			},
		},
		{
			name: "int64 max value",
			raw:  `{"type":"int64","operation":"set","value":9223372036854775807}`,
			want: TypedSearchAttribute{
				Type:      IntType,
				Operation: "set",
				Value:     int64(math.MaxInt64),
			},
		},
		{
			name: "int64 min value",
			raw:  `{"type":"int64","operation":"set","value":-9223372036854775808}`,
			want: TypedSearchAttribute{
				Type:      IntType,
				Operation: "set",
				Value:     int64(math.MinInt64),
			},
		},
		{
			name: "int64 from string",
			raw:  `{"type":"int64","operation":"set","value":"9007199254740993"}`,
			want: TypedSearchAttribute{
				Type:      IntType,
				Operation: "set",
				Value:     int64(9007199254740993),
			},
		},
		{
			name: "int64 unset omits value",
			raw:  `{"type":"int64","operation":"unset"}`,
			want: TypedSearchAttribute{
				Type:      IntType,
				Operation: TypedSearchAttributeOperationUnset,
				Value:     nil,
			},
		},
		{
			name: "bool value",
			raw:  `{"type":"bool","operation":"set","value":true}`,
			want: TypedSearchAttribute{
				Type:      BoolType,
				Operation: "set",
				Value:     true,
			},
		},
		{
			name: "float64 value",
			raw:  `{"type":"float64","operation":"set","value":3.25}`,
			want: TypedSearchAttribute{
				Type:      FloatType,
				Operation: "set",
				Value:     3.25,
			},
		},
		{
			name: "keyword list value",
			raw:  `{"type":"keyword_list","operation":"set","value":["a","b"]}`,
			want: TypedSearchAttribute{
				Type:      KeywordListType,
				Operation: "set",
				Value:     []any{"a", "b"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got TypedSearchAttribute
			require.NoError(t, json.Unmarshal([]byte(tt.raw), &got, jsonv1.DefaultOptionsV1()))
			require.Equal(t, tt.want, got)
		})
	}
}

func TestWorkerInfo_UnmarshalJSON_PollerBehaviors(t *testing.T) {
	tests := []struct {
		name       string
		raw        string
		wantErr    string
		checkOptFn func(t *testing.T, wi WorkerInfo)
	}{
		{
			name: "nexus simple maximum poller behavior",
			raw: `{
				"TaskQueue": "nexus-tq",
				"Options": {
					"MaxConcurrentActivityExecutionSize": 10,
					"StickyScheduleToStartTimeout": 5000000000,
					"MaxEagerActivityReservationsPerWorkflowTask": 4,
					"DisablePayloadErrorLimit": true,
					"NexusTaskPollerBehavior": {"type": "simple_maximum", "maximum": 7},
					"DeploymentOptions": {
						"UseVersioning": true,
						"Version": {"DeploymentName": "dep", "BuildId": "b1"},
						"DefaultVersioningBehavior": 2
					}
				},
				"Workflows": [{"name": "Wf", "queries": ["q"], "signals": ["s"], "versioning_behavior": 1, "dynamic": true}],
				"Activities": [{"Name": "Act"}],
				"PhpSdkVersion": "2.20.0",
				"Flags": {"ApiKey": "k"},
				"NexusServices": [{"name": "Svc", "operations": ["op"]}]
			}`,
			checkOptFn: func(t *testing.T, wi WorkerInfo) {
				assert.Equal(t, "nexus-tq", wi.TaskQueue)
				assert.Equal(t, 10, wi.Options.MaxConcurrentActivityExecutionSize)
				assert.Equal(t, 5*time.Second, wi.Options.StickyScheduleToStartTimeout)
				require.NotNil(t, wi.Options.MaxEagerActivityReservationsPerWorkflowTask)
				assert.Equal(t, 4, *wi.Options.MaxEagerActivityReservationsPerWorkflowTask)
				assert.True(t, wi.Options.DisablePayloadErrorLimit)
				assert.Equal(t, worker.NewPollerBehaviorSimpleMaximum(worker.PollerBehaviorSimpleMaximumOptions{
					MaximumNumberOfPollers: 7,
				}), wi.Options.NexusTaskPollerBehavior)
				assert.True(t, wi.Options.DeploymentOptions.UseVersioning)
				assert.Equal(t, "dep", wi.Options.DeploymentOptions.Version.DeploymentName)
				assert.Equal(t, "b1", wi.Options.DeploymentOptions.Version.BuildID)
				assert.Equal(t, workflow.VersioningBehaviorAutoUpgrade, wi.Options.DeploymentOptions.DefaultVersioningBehavior)
				require.Len(t, wi.Workflows, 1)
				assert.Equal(t, "Wf", wi.Workflows[0].Name)
				assert.True(t, wi.Workflows[0].Dynamic)
				require.Len(t, wi.Activities, 1)
				assert.Equal(t, "Act", wi.Activities[0].Name)
				require.Len(t, wi.NexusServices, 1)
				assert.Equal(t, "Svc", wi.NexusServices[0].Name)
			},
		},
		{
			name: "all three poller behaviors with autoscaling and simple maximum",
			raw: `{
				"TaskQueue": "tq",
				"Options": {
					"WorkflowTaskPollerBehavior": {"type": "autoscaling", "minimum": 2, "maximum": 12, "initial": 4},
					"ActivityTaskPollerBehavior": {"type": "simple_maximum", "maximum": 6},
					"NexusTaskPollerBehavior": {"type": "autoscaling", "minimum": 1, "maximum": 9, "initial": 3}
				}
			}`,
			checkOptFn: func(t *testing.T, wi WorkerInfo) {
				assert.Equal(t, worker.NewPollerBehaviorAutoscaling(worker.PollerBehaviorAutoscalingOptions{
					MinimumNumberOfPollers: 2,
					MaximumNumberOfPollers: 12,
					InitialNumberOfPollers: 4,
				}), wi.Options.WorkflowTaskPollerBehavior)
				assert.Equal(t, worker.NewPollerBehaviorSimpleMaximum(worker.PollerBehaviorSimpleMaximumOptions{
					MaximumNumberOfPollers: 6,
				}), wi.Options.ActivityTaskPollerBehavior)
				assert.Equal(t, worker.NewPollerBehaviorAutoscaling(worker.PollerBehaviorAutoscalingOptions{
					MinimumNumberOfPollers: 1,
					MaximumNumberOfPollers: 9,
					InitialNumberOfPollers: 3,
				}), wi.Options.NexusTaskPollerBehavior)
			},
		},
		{
			name: "null poller behavior stays nil",
			raw: `{
				"TaskQueue": "tq",
				"Options": {
					"NexusTaskPollerBehavior": null,
					"WorkflowTaskPollerBehavior": null,
					"ActivityTaskPollerBehavior": null
				}
			}`,
			checkOptFn: func(t *testing.T, wi WorkerInfo) {
				assert.Nil(t, wi.Options.NexusTaskPollerBehavior)
				assert.Nil(t, wi.Options.WorkflowTaskPollerBehavior)
				assert.Nil(t, wi.Options.ActivityTaskPollerBehavior)
			},
		},
		{
			name: "unknown poller behavior type fails",
			raw: `{
				"TaskQueue": "tq",
				"Options": {
					"NexusTaskPollerBehavior": {"type": "unknown", "maximum": 5}
				}
			}`,
			wantErr: "unknown",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var wi WorkerInfo
			err := jsonv1.Unmarshal([]byte(tt.raw), &wi)
			if tt.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			tt.checkOptFn(t, wi)
		})
	}
}

package proto

import (
	"log/slog"
	"testing"
	"time"

	protocolV1 "github.com/roadrunner-server/api-go/v6/temporal/v1"
	"github.com/roadrunner-server/pool/v2/payload"
	"github.com/stretchr/testify/require"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/proto"
)

// The PHP SDK wire format uses encoding/json v1 semantics.
func TestDecodeCommandOptions(t *testing.T) {
	tests := []struct {
		name    string
		options string
		want    internal.ExecuteActivity
	}{
		{
			name:    "duration as nanoseconds",
			options: `{"name":"a","options":{"TaskQueueName":"q","ScheduleToCloseTimeout":1000000000}}`,
			want:    internal.ExecuteActivity{Name: "a"},
		},
		{
			name:    "case-insensitive field names",
			options: `{"Name":"a","options":{"taskqueuename":"q","scheduletoclosetimeout":1000000000}}`,
			want:    internal.ExecuteActivity{Name: "a"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.want.Options.TaskQueueName = "q"
			tt.want.Options.ScheduleToCloseTimeout = time.Second

			body, err := proto.Marshal(&protocolV1.Frame{Messages: []*protocolV1.Message{
				{Command: "ExecuteActivity", Options: []byte(tt.options)},
			}})
			require.NoError(t, err)

			var out []*internal.Message
			c := NewCodec(slog.Default(), converter.GetDefaultDataConverter())
			require.NoError(t, c.Decode(&payload.Payload{Body: body}, &out))
			require.Len(t, out, 1)
			require.Equal(t, &tt.want, out[0].Command)
		})
	}
}

// The PHP SDK sends `{"ms": N}` and adds `summary` only when TimerOptions are set.
func TestDecodeNewTimerOptions(t *testing.T) {
	tests := []struct {
		name    string
		options string
		want    internal.NewTimer
	}{
		{
			name:    "with summary",
			options: `{"ms":1500,"summary":"rr-timer-summary"}`,
			want:    internal.NewTimer{Milliseconds: 1500, Summary: "rr-timer-summary"},
		},
		{
			name:    "without summary",
			options: `{"ms":1500}`,
			want:    internal.NewTimer{Milliseconds: 1500},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := proto.Marshal(&protocolV1.Frame{Messages: []*protocolV1.Message{
				{Command: "NewTimer", Options: []byte(tt.options)},
			}})
			require.NoError(t, err)

			var out []*internal.Message
			c := NewCodec(slog.Default(), converter.GetDefaultDataConverter())
			require.NoError(t, c.Decode(&payload.Payload{Body: body}, &out))
			require.Len(t, out, 1)
			require.Equal(t, &tt.want, out[0].Command)
			require.Equal(t, 1500*time.Millisecond, out[0].Command.(*internal.NewTimer).ToDuration())
		})
	}
}

func TestEncodeContextOmitsEmptyFields(t *testing.T) {
	p := &payload.Payload{}
	c := NewCodec(slog.Default(), converter.GetDefaultDataConverter())
	require.NoError(t, c.Encode(&internal.Context{}, p, &internal.Message{Command: internal.GetWorkerInfo{}}))
	require.JSONEq(t, `{"rr_id":"","continue_as_new_suggested":false}`, string(p.Context))
}

func TestDecodeExecuteNexusOperation(t *testing.T) {
	tests := []struct {
		name    string
		options string
		want    internal.ExecuteNexusOperation
	}{
		{
			name:    "full options with nanosecond durations and headers",
			options: `{"endpoint":"ep","service":"GreetingService","operation":"greet","options":{"scheduleToCloseTimeout":30000000000,"scheduleToStartTimeout":5000000000,"startToCloseTimeout":10000000000,"cancellationType":2,"summary":"call greet"},"nexusHeaders":{"x-trace":"abc"}}`,
			want: internal.ExecuteNexusOperation{
				Endpoint:  "ep",
				Service:   "GreetingService",
				Operation: "greet",
				Options: internal.NexusOperationOptions{
					ScheduleToCloseTimeout: 30 * time.Second,
					ScheduleToStartTimeout: 5 * time.Second,
					StartToCloseTimeout:    10 * time.Second,
					CancellationType:       2,
					Summary:                "call greet",
				},
				NexusHeaders: map[string]string{"x-trace": "abc"},
			},
		},
		{
			name:    "empty options and empty headers object",
			options: `{"endpoint":"ep","service":"GreetingService","operation":"greet","options":{},"nexusHeaders":{}}`,
			want: internal.ExecuteNexusOperation{
				Endpoint:     "ep",
				Service:      "GreetingService",
				Operation:    "greet",
				NexusHeaders: map[string]string{},
			},
		},
	}

	c := NewCodec(slog.Default(), converter.GetDefaultDataConverter())
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := proto.Marshal(&protocolV1.Frame{Messages: []*protocolV1.Message{
				{Command: "ExecuteNexusOperation", Options: []byte(tt.options)},
			}})
			require.NoError(t, err)

			var out []*internal.Message
			require.NoError(t, c.Decode(&payload.Payload{Body: body}, &out))
			require.Len(t, out, 1)
			require.Equal(t, &tt.want, out[0].Command)
		})
	}
}

func TestCommandName_RejectsPHPToGoNexusCommands(t *testing.T) {
	tests := []struct {
		name string
		cmd  any
	}{
		{name: "ExecuteNexusOperation", cmd: internal.ExecuteNexusOperation{}},
		{name: "GetNexusOperationStarted", cmd: internal.GetNexusOperationStarted{}},
		{name: "NexusOperationStarted", cmd: internal.NexusOperationStarted{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := internal.CommandName(tt.cmd)
			require.Error(t, err)
		})
	}
}

func TestEncodeCancelWorkflow(t *testing.T) {
	tests := []struct {
		name    string
		cmd     internal.CancelWorkflow
		wantOpt string
	}{
		{
			name:    "with cause",
			cmd:     internal.CancelWorkflow{RunID: "run-1", Cause: "because"},
			wantOpt: `{"runId":"run-1","cause":"because"}`,
		},
		{
			name:    "without cause",
			cmd:     internal.CancelWorkflow{RunID: "run-1"},
			wantOpt: `{"runId":"run-1"}`,
		},
	}

	c := NewCodec(slog.Default(), converter.GetDefaultDataConverter())
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &payload.Payload{}
			require.NoError(t, c.Encode(&internal.Context{}, p, &internal.Message{ID: 1, Command: tt.cmd}))

			frame := &protocolV1.Frame{}
			require.NoError(t, proto.Unmarshal(p.Body, frame))
			require.Len(t, frame.Messages, 1)
			require.Equal(t, "CancelWorkflow", frame.Messages[0].Command)
			require.JSONEq(t, tt.wantOpt, string(frame.Messages[0].Options))
		})
	}
}

func TestDecodeCancelExternalWorkflow(t *testing.T) {
	tests := []struct {
		name    string
		options string
		want    internal.CancelExternalWorkflow
	}{
		{
			name:    "with reason",
			options: `{"namespace":"ns","workflowID":"wf-1","runID":"run-1","reason":"because"}`,
			want: internal.CancelExternalWorkflow{
				Namespace:  "ns",
				WorkflowID: "wf-1",
				RunID:      "run-1",
				Reason:     "because",
			},
		},
		{
			name:    "without reason",
			options: `{"namespace":"ns","workflowID":"wf-1","runID":"run-1"}`,
			want: internal.CancelExternalWorkflow{
				Namespace:  "ns",
				WorkflowID: "wf-1",
				RunID:      "run-1",
			},
		},
		{
			name:    "null reason",
			options: `{"namespace":"ns","workflowID":"wf-1","runID":"run-1","reason":null}`,
			want: internal.CancelExternalWorkflow{
				Namespace:  "ns",
				WorkflowID: "wf-1",
				RunID:      "run-1",
			},
		},
	}

	c := NewCodec(slog.Default(), converter.GetDefaultDataConverter())
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := proto.Marshal(&protocolV1.Frame{Messages: []*protocolV1.Message{
				{Command: "CancelExternalWorkflow", Options: []byte(tt.options)},
			}})
			require.NoError(t, err)

			var out []*internal.Message
			require.NoError(t, c.Decode(&payload.Payload{Body: body}, &out))
			require.Len(t, out, 1)
			require.Equal(t, &tt.want, out[0].Command)
		})
	}
}

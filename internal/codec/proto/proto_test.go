package proto

import (
	"bytes"
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"testing"
	"time"

	protocolV1 "github.com/roadrunner-server/api-go/v6/temporal/v1"
	"github.com/roadrunner-server/pool/v2/payload"
	"github.com/stretchr/testify/require"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	commonpb "go.temporal.io/api/common/v1"
	failurepb "go.temporal.io/api/failure/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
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

func TestDecodeWorkerInfo_FailurePollerBehaviorAndNilDest(t *testing.T) {
	c := NewCodec(slog.Default(), converter.GetDefaultDataConverter())

	t.Run("php failure response returns converted error", func(t *testing.T) {
		body, err := proto.Marshal(&protocolV1.Frame{Messages: []*protocolV1.Message{
			{
				Id: 0,
				Failure: &failurepb.Failure{
					Message: "worker boot failed",
					Source:  "PHP_SDK",
					FailureInfo: &failurepb.Failure_ApplicationFailureInfo{
						ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{
							Type:         "RuntimeException",
							NonRetryable: true,
						},
					},
				},
			},
		}})
		require.NoError(t, err)

		var wi []*internal.WorkerInfo
		err = c.DecodeWorkerInfo(&payload.Payload{Body: body}, &wi)
		require.Error(t, err)
		require.Contains(t, err.Error(), "worker boot failed")
		appErr, ok := errors.AsType[*temporal.ApplicationError](err)
		require.True(t, ok)
		require.Equal(t, "RuntimeException", appErr.Type())
		require.Empty(t, wi)
	})

	t.Run("worker info with nexus poller behavior decodes", func(t *testing.T) {
		raw := []byte(`{
			"TaskQueue": "nexus-tq",
			"Options": {
				"NexusTaskPollerBehavior": {"type": "autoscaling", "minimum": 2, "maximum": 10, "initial": 4}
			},
			"Activities": [{"Name": "Greet"}]
		}`)
		body, err := proto.Marshal(&protocolV1.Frame{Messages: []*protocolV1.Message{
			{
				Id: 0,
				Payloads: &commonpb.Payloads{Payloads: []*commonpb.Payload{
					{
						Metadata: map[string][]byte{"encoding": []byte("json/plain")},
						Data:     raw,
					},
				}},
			},
		}})
		require.NoError(t, err)

		var wi []*internal.WorkerInfo
		require.NoError(t, c.DecodeWorkerInfo(&payload.Payload{Body: body}, &wi))
		require.Len(t, wi, 1)
		require.Equal(t, "nexus-tq", wi[0].TaskQueue)
		require.Equal(t, worker.NewPollerBehaviorAutoscaling(worker.PollerBehaviorAutoscalingOptions{
			MinimumNumberOfPollers: 2,
			MaximumNumberOfPollers: 10,
			InitialNumberOfPollers: 4,
		}), wi[0].Options.NexusTaskPollerBehavior)
	})

	t.Run("nil destination returns error without panic", func(t *testing.T) {
		require.NotPanics(t, func() {
			err := c.DecodeWorkerInfo(&payload.Payload{}, nil)
			require.Error(t, err)
		})
	})
}

func TestDecode_NullAndEmptyOptions(t *testing.T) {
	c := NewCodec(slog.Default(), converter.GetDefaultDataConverter())

	tests := []struct {
		name    string
		cmd     string
		opts    []byte
		wantCmd any
		wantErr bool
	}{
		{
			name:    "null options does not wipe command",
			cmd:     "CompleteWorkflow",
			opts:    []byte("null"),
			wantCmd: &internal.CompleteWorkflow{},
		},
		{
			name:    "empty options allowed for CompleteWorkflow",
			cmd:     "CompleteWorkflow",
			opts:    nil,
			wantCmd: &internal.CompleteWorkflow{},
		},
		{
			name:    "empty options allowed for Panic",
			cmd:     "Panic",
			opts:    nil,
			wantCmd: &internal.Panic{},
		},
		{
			name:    "empty options rejected for ExecuteActivity",
			cmd:     "ExecuteActivity",
			opts:    nil,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := proto.Marshal(&protocolV1.Frame{Messages: []*protocolV1.Message{
				{Id: 1, Command: tt.cmd, Options: tt.opts},
			}})
			require.NoError(t, err)

			var out []*internal.Message
			err = c.Decode(&payload.Payload{Body: body}, &out)
			if tt.wantErr {
				require.Error(t, err)
				require.Empty(t, out)
				return
			}
			require.NoError(t, err)
			require.Len(t, out, 1)
			require.True(t, out[0].IsCommand())
			require.Equal(t, tt.wantCmd, out[0].Command)
		})
	}
}

func TestCodec_NilGuardsAndRollback(t *testing.T) {
	t.Run("NewCodec defaults nil logger and nil data converter", func(t *testing.T) {
		c := NewCodec(nil, nil)
		require.NotPanics(t, func() {
			p := &payload.Payload{}
			require.NoError(t, c.Encode(&internal.Context{}, p, &internal.Message{ID: 1, Command: internal.GetWorkerInfo{}}))
		})
	})

	c := NewCodec(slog.Default(), converter.GetDefaultDataConverter())

	t.Run("Decode rejects nil result destination", func(t *testing.T) {
		require.NotPanics(t, func() {
			require.Error(t, c.Decode(&payload.Payload{Body: []byte{1}}, nil))
		})
	})

	t.Run("Decode ignores nil payload without panic", func(t *testing.T) {
		var out []*internal.Message
		require.NotPanics(t, func() {
			require.NoError(t, c.Decode(nil, &out))
		})
		require.Empty(t, out)
	})

	t.Run("Decode rolls back partial messages on error", func(t *testing.T) {
		body, err := proto.Marshal(&protocolV1.Frame{Messages: []*protocolV1.Message{
			{Id: 1, Command: "NewTimer", Options: []byte(`{"ms":100}`)},
			{Id: 2, Command: "UnknownCommand", Options: []byte(`{}`)},
		}})
		require.NoError(t, err)

		existing := &internal.Message{ID: 99}
		out := []*internal.Message{existing}
		require.Error(t, c.Decode(&payload.Payload{Body: body}, &out))
		require.Equal(t, []*internal.Message{existing}, out)
	})

	t.Run("Encode rejects nil context, payload, or message", func(t *testing.T) {
		require.Error(t, c.Encode(nil, &payload.Payload{}, &internal.Message{}))
		require.Error(t, c.Encode(&internal.Context{}, nil, &internal.Message{}))
		require.Error(t, c.Encode(&internal.Context{}, &payload.Payload{}, nil))
	})
}

func TestCodec_DebugLogsCaptureEncodedData(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	c := NewCodec(logger, converter.GetDefaultDataConverter())

	p := &payload.Payload{}
	require.NoError(t, c.Encode(&internal.Context{TaskQueue: "tq-debug", RrID: "run-1"}, p, &internal.Message{
		ID:      7,
		Command: internal.CancelWorkflow{RunID: "wf-run", Cause: "stop"},
	}))

	logged := buf.String()
	require.Contains(t, logged, "CancelWorkflow")
	require.Contains(t, logged, "wf-run")
	require.Contains(t, logged, "tq-debug")
	require.NotContains(t, logged, `context=""`)

	buf.Reset()
	body, err := proto.Marshal(&protocolV1.Frame{Messages: []*protocolV1.Message{
		{Id: 8, Command: "NewTimer", Options: []byte(`{"ms":500,"summary":"wait"}`)},
	}})
	require.NoError(t, err)

	var out []*internal.Message
	require.NoError(t, c.Decode(&payload.Payload{Body: body}, &out))
	decodedLog := buf.String()
	require.Contains(t, decodedLog, "NewTimer")
	require.Contains(t, decodedLog, "options=")
	require.NotContains(t, decodedLog, "data=")
	require.Contains(t, decodedLog, "wait")
}

func TestEncodeContext_MatchesV1JSON(t *testing.T) {
	allASCII := make([]byte, 128)
	for i := range allASCII {
		allASCII[i] = byte(i)
	}

	tests := []struct {
		name           string
		ctx            internal.Context
		marshalOnlyUTF bool
	}{
		{
			name: "empty context omits taskQueue",
			ctx:  internal.Context{},
		},
		{
			name: "full workflow context",
			ctx: internal.Context{
				TaskQueue:              "default",
				TickTime:               "2026-12-26T15:00:00Z",
				Replay:                 true,
				HistoryLen:             42,
				HistorySize:            1024,
				RrID:                   "rr-run-123",
				ContinueAsNewSuggested: true,
			},
		},
		{
			name: "special characters and html escaping",
			ctx: internal.Context{
				TaskQueue: `tq-"a"\<b>&c` + "\b\f\t\r\n\x00\x1f",
				RrID:      "line\nbreak\u2028\u2029",
			},
		},
		{
			name: "all ascii bytes",
			ctx: internal.Context{
				TaskQueue: string(allASCII),
				RrID:      "rr-ascii",
			},
		},
		{
			name: "valid non-ascii utf-8",
			ctx: internal.Context{
				TaskQueue: "queue-очередь-キュー",
				RrID:      "rr-1",
			},
		},
		{
			name: "invalid utf-8 matches v1 replacement",
			ctx: internal.Context{
				TaskQueue: string([]byte{0xff, 0xfe, 'q'}),
				RrID:      "id",
			},
			// Protobuf rejects invalid UTF-8 in string fields during Frame marshaling.
			marshalOnlyUTF: true,
		},
	}

	c := NewCodec(slog.Default(), converter.GetDefaultDataConverter())
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want, err := json.Marshal(&tt.ctx, jsonv1.DefaultOptionsV1())
			require.NoError(t, err)

			got, err := c.marshalContext(nil, &tt.ctx)
			require.NoError(t, err)
			require.Equal(t, string(want), string(got))

			if !tt.marshalOnlyUTF {
				p := &payload.Payload{}
				require.NoError(t, c.Encode(&tt.ctx, p, &internal.Message{ID: 1, Command: internal.GetWorkerInfo{}}))
				require.Equal(t, string(want), string(p.Context))
			}
		})
	}
}

func TestMarshalContext_ZeroAllocsWithPooledBuffer(t *testing.T) {
	c := NewCodec(slog.Default(), converter.GetDefaultDataConverter())
	ctx := &internal.Context{
		TaskQueue:              "default",
		TickTime:               "2026-12-26T15:00:00Z",
		Replay:                 true,
		HistoryLen:             42,
		HistorySize:            1024,
		RrID:                   "rr-run-123",
		ContinueAsNewSuggested: true,
	}
	dst := make([]byte, 0, 256)

	allocs := testing.AllocsPerRun(100, func() {
		var err error
		dst, err = c.marshalContext(dst[:0], ctx)
		if err != nil {
			panic(err)
		}
	})
	require.Zero(t, allocs)
}

func TestEncodeInvokeUpdate_Replay(t *testing.T) {
	tests := []struct {
		name    string
		cmd     internal.InvokeUpdate
		wantOpt string
	}{
		{
			name:    "replay false omits replay key",
			cmd:     internal.InvokeUpdate{UpdateID: "u1", RunID: "r1", Name: "upd", Type: "execute"},
			wantOpt: `{"updateId":"u1","runId":"r1","name":"upd","type":"execute"}`,
		},
		{
			name:    "replay true emits replay key",
			cmd:     internal.InvokeUpdate{UpdateID: "u1", RunID: "r1", Name: "upd", Type: "execute", Replay: true},
			wantOpt: `{"updateId":"u1","runId":"r1","name":"upd","type":"execute","replay":true}`,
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
			require.Equal(t, "InvokeUpdate", frame.Messages[0].Command)
			require.JSONEq(t, tt.wantOpt, string(frame.Messages[0].Options))
		})
	}
}

func TestEncodeNexusCommands_Endpoint(t *testing.T) {
	tests := []struct {
		name        string
		cmd         any
		wantCmdName string
		wantOpt     string
	}{
		{
			name:        "invoke without endpoint omits endpoint",
			cmd:         internal.InvokeNexusOperation{Service: "S", Operation: "O", RequestID: "req-1"},
			wantCmdName: "InvokeNexusOperation",
			wantOpt:     `{"service":"S","operation":"O","requestId":"req-1"}`,
		},
		{
			name:        "invoke with endpoint emits endpoint",
			cmd:         internal.InvokeNexusOperation{Service: "S", Operation: "O", Endpoint: "ep-1", RequestID: "req-1"},
			wantCmdName: "InvokeNexusOperation",
			wantOpt:     `{"service":"S","operation":"O","endpoint":"ep-1","requestId":"req-1"}`,
		},
		{
			name:        "cancel without endpoint omits endpoint",
			cmd:         internal.CancelNexusOperation{Service: "S", Operation: "O", OperationToken: "tok-1"},
			wantCmdName: "CancelNexusOperation",
			wantOpt:     `{"service":"S","operation":"O","operationToken":"tok-1"}`,
		},
		{
			name:        "cancel with endpoint emits endpoint",
			cmd:         internal.CancelNexusOperation{Service: "S", Operation: "O", Endpoint: "ep-1", OperationToken: "tok-1"},
			wantCmdName: "CancelNexusOperation",
			wantOpt:     `{"service":"S","operation":"O","endpoint":"ep-1","operationToken":"tok-1"}`,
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
			require.Equal(t, tt.wantCmdName, frame.Messages[0].Command)
			require.JSONEq(t, tt.wantOpt, string(frame.Messages[0].Options))
		})
	}
}

func TestEncode_ReusesBoundedPayloadBuffers(t *testing.T) {
	c := NewCodec(slog.Default(), converter.GetDefaultDataConverter())
	ctx := &internal.Context{TaskQueue: "default", TickTime: "2026-12-26T15:00:00Z", RrID: "run-1"}
	msg := &internal.Message{ID: 1, Command: internal.GetWorkerInfo{RRVersion: "2026.1", WWPID: 12}}

	// Bounded capacity buffers (<= maxPooledBufSize) are reused in place.
	ctxBacking := make([]byte, 0, 256)
	bodyBacking := make([]byte, 0, 256)
	p := &payload.Payload{Context: ctxBacking, Body: bodyBacking}

	require.NoError(t, c.Encode(ctx, p, msg))
	require.Equal(t, 256, cap(p.Context))
	require.Equal(t, 256, cap(p.Body))

	// Oversized buffers (> maxPooledBufSize) are replaced to avoid retaining large arrays.
	p.Context = make([]byte, 0, maxPooledBufSize+1024)
	p.Body = make([]byte, 0, maxPooledBufSize+1024)
	require.NoError(t, c.Encode(ctx, p, msg))
	require.LessOrEqual(t, cap(p.Context), maxPooledBufSize)
	require.LessOrEqual(t, cap(p.Body), maxPooledBufSize)
}

func TestDecode_UpsertWorkflowTypedSearchAttributes_Int64(t *testing.T) {
	c := NewCodec(slog.Default(), converter.GetDefaultDataConverter())
	body, err := proto.Marshal(&protocolV1.Frame{Messages: []*protocolV1.Message{
		{
			Id:      5,
			Command: "UpsertWorkflowTypedSearchAttributes",
			Options: []byte(`{"search_attributes":{"BigInt":{"type":"int64","operation":"set","value":9007199254740993}}}`),
		},
	}})
	require.NoError(t, err)

	var out []*internal.Message
	require.NoError(t, c.Decode(&payload.Payload{Body: body}, &out))
	require.Len(t, out, 1)

	cmd, ok := out[0].Command.(*internal.UpsertWorkflowTypedSearchAttributes)
	require.True(t, ok)
	require.Contains(t, cmd.SearchAttributes, "BigInt")
	require.Equal(t, int64(9007199254740993), cmd.SearchAttributes["BigInt"].Value)
}

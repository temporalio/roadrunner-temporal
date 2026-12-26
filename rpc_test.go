package rrtemporal

import (
	"context"
	stderr "errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	protoApi "github.com/roadrunner-server/api-go/v6/temporal/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/temporalio/roadrunner-temporal/v6/aggregatedpool"
	"github.com/temporalio/roadrunner-temporal/v6/api"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/activity"
	tclient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/interceptor"
	sdktemporal "go.temporal.io/sdk/temporal"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestHeartbeatResponse(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		cause error
		want  RecordHeartbeatResponse
	}{
		{
			name:  "active context with nil cause",
			cause: nil,
			want:  RecordHeartbeatResponse{},
		},
		{
			name:  "activity paused",
			cause: activity.ErrActivityPaused,
			want:  RecordHeartbeatResponse{Paused: true},
		},
		{
			name:  "activity reset",
			cause: activity.ErrActivityReset,
			want:  RecordHeartbeatResponse{Reset: true},
		},
		{
			name:  "server cancel request",
			cause: sdktemporal.NewCanceledError(),
			want:  RecordHeartbeatResponse{Canceled: true},
		},
		{
			name:  "activity not found error",
			cause: serviceerror.NewNotFound("activity not found"),
			want:  RecordHeartbeatResponse{Canceled: true, Error: "activity not found"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancelCause(t.Context())
			if tc.cause != nil {
				cancel(tc.cause)
			} else {
				defer cancel(nil)
			}

			require.Equal(t, tc.want, heartbeatResponse(ctx))
		})
	}
}

type stubHistoryIterator struct {
	events []*historypb.HistoryEvent
	idx    int
	err    error
}

func (s *stubHistoryIterator) HasNext() bool {
	return s.err != nil || s.idx < len(s.events)
}

func (s *stubHistoryIterator) Next() (*historypb.HistoryEvent, error) {
	if s.err != nil {
		err := s.err
		s.err = nil
		return nil, err
	}
	ev := s.events[s.idx]
	s.idx++
	return ev, nil
}

type stubHistoryClient struct {
	tclient.Client
	iter tclient.HistoryEventIterator
}

func (c *stubHistoryClient) GetWorkflowHistory(
	_ context.Context,
	_ string,
	_ string,
	_ bool,
	_ enumspb.HistoryEventFilterType,
) tclient.HistoryEventIterator {
	return c.iter
}

func TestRPC_NilClientDoesNotPanic(t *testing.T) {
	t.Parallel()

	p := &Plugin{
		log:      slog.New(slog.DiscardHandler),
		temporal: &temporal{},
	}
	r := p.RPC().(*rpc)

	req := &protoApi.ReplayRequest{
		WorkflowType: &commonpb.WorkflowType{Name: "TestWorkflow"},
		WorkflowExecution: &commonpb.WorkflowExecution{
			WorkflowId: "wf-1",
			RunId:      "run-1",
		},
		SavePath: filepath.Join(t.TempDir(), "history.json"),
	}

	t.Run("ReplayWorkflow", func(t *testing.T) {
		t.Parallel()

		out := &protoApi.ReplayResponse{}
		require.NoError(t, r.ReplayWorkflow(req, out))
		require.NotNil(t, out.GetStatus())
		assert.Equal(t, int32(codes.Internal), out.GetStatus().GetCode())
	})

	t.Run("DownloadWorkflowHistory", func(t *testing.T) {
		t.Parallel()

		downloadReq := &protoApi.ReplayRequest{
			WorkflowType:      req.GetWorkflowType(),
			WorkflowExecution: req.GetWorkflowExecution(),
			SavePath:          filepath.Join(t.TempDir(), "history.json"),
		}
		out := &protoApi.ReplayResponse{}
		require.NoError(t, r.DownloadWorkflowHistory(downloadReq, out))
		require.NotNil(t, out.GetStatus())
		assert.Equal(t, int32(codes.Internal), out.GetStatus().GetCode())
		_, statErr := os.Stat(downloadReq.GetSavePath())
		assert.ErrorIs(t, statErr, os.ErrNotExist)
	})
}

func TestDownloadWorkflowHistory_EmptyWorkflowTypeAndAtomicWrite(t *testing.T) {
	t.Parallel()

	t.Run("fetch error does not create or truncate target file", func(t *testing.T) {
		t.Parallel()

		target := filepath.Join(t.TempDir(), "existing.json")
		require.NoError(t, os.WriteFile(target, []byte("keep-me"), 0o600))

		p := &Plugin{
			log: slog.New(slog.DiscardHandler),
			temporal: &temporal{
				client: &stubHistoryClient{
					iter: &stubHistoryIterator{err: stderr.New("history stream failed")},
				},
			},
		}
		r := p.RPC().(*rpc)

		out := &protoApi.ReplayResponse{}
		require.NoError(t, r.DownloadWorkflowHistory(&protoApi.ReplayRequest{
			WorkflowExecution: &commonpb.WorkflowExecution{
				WorkflowId: "wf-1",
				RunId:      "run-1",
			},
			SavePath: target,
		}, out))

		require.NotNil(t, out.GetStatus())
		assert.Equal(t, int32(codes.Internal), out.GetStatus().GetCode())
		assert.Contains(t, out.GetStatus().GetMessage(), "history stream failed")

		got, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, "keep-me", string(got))
	})

	t.Run("allows empty workflow type and writes history JSON", func(t *testing.T) {
		t.Parallel()

		target := filepath.Join(t.TempDir(), "downloaded.json")
		p := &Plugin{
			log: slog.New(slog.DiscardHandler),
			temporal: &temporal{
				client: &stubHistoryClient{
					iter: &stubHistoryIterator{
						events: []*historypb.HistoryEvent{
							{EventId: 1, EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED},
						},
					},
				},
			},
		}
		r := p.RPC().(*rpc)

		out := &protoApi.ReplayResponse{}
		require.NoError(t, r.DownloadWorkflowHistory(&protoApi.ReplayRequest{
			WorkflowExecution: &commonpb.WorkflowExecution{
				WorkflowId: "wf-1",
				RunId:      "run-1",
			},
			SavePath: target,
		}, out))

		require.NotNil(t, out.GetStatus())
		assert.Equal(t, int32(codes.OK), out.GetStatus().GetCode())

		raw, err := os.ReadFile(target)
		require.NoError(t, err)
		var hist historypb.History
		require.NoError(t, protojson.Unmarshal(raw, &hist))
		require.Len(t, hist.GetEvents(), 1)
		assert.Equal(t, int64(1), hist.GetEvents()[0].GetEventId())
	})
}

func TestReplayWorkflowHistory_InvalidInputStatus(t *testing.T) {
	t.Parallel()

	p := &Plugin{
		log:      slog.New(slog.DiscardHandler),
		temporal: &temporal{},
	}
	r := p.RPC().(*rpc)

	cases := []struct {
		name string
		req  *protoApi.History
	}{
		{
			name: "nil history",
			req: &protoApi.History{
				WorkflowType: &commonpb.WorkflowType{Name: "TestWorkflow"},
			},
		},
		{
			name: "empty workflow name",
			req: &protoApi.History{
				History: &historypb.History{},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			out := &protoApi.ReplayResponse{}
			require.NoError(t, r.ReplayWorkflowHistory(tc.req, out))
			require.NotNil(t, out.GetStatus())
			assert.Equal(t, int32(codes.InvalidArgument), out.GetStatus().GetCode())
		})
	}
}

type stubWorkerInterceptorPlugin struct {
	name string
}

func (s stubWorkerInterceptorPlugin) Name() string { return s.name }
func (stubWorkerInterceptorPlugin) WorkerInterceptor() interceptor.WorkerInterceptor {
	return &interceptor.WorkerInterceptorBase{}
}

func TestNewReplayer_StatusAndOptions(t *testing.T) {
	t.Parallel()

	t.Run("uninitialized workflow definition returns Internal status", func(t *testing.T) {
		t.Parallel()

		p := &Plugin{
			log:      slog.New(slog.DiscardHandler),
			temporal: &temporal{},
		}
		r := p.RPC().(*rpc)

		replayer, st := r.newReplayer("TestWorkflow")
		assert.Nil(t, replayer)
		require.NotNil(t, st)
		assert.Equal(t, int32(codes.Internal), st.GetCode())
	})

	t.Run("missing configured interceptor fails replayer creation", func(t *testing.T) {
		t.Parallel()

		p := &Plugin{
			log:    slog.New(slog.DiscardHandler),
			config: &Config{Interceptors: []string{"missing-interceptor"}},
			temporal: &temporal{
				interceptors: map[string]api.Interceptor{},
			},
		}
		p.temporal.rrWorkflowDef.Store(aggregatedpool.NewWorkflowDefinition(nil, nil, nil, slog.New(slog.DiscardHandler)))
		r := p.RPC().(*rpc)

		replayer, st := r.newReplayer("TestWorkflow")
		assert.Nil(t, replayer)
		require.NotNil(t, st)
		assert.Equal(t, int32(codes.Internal), st.GetCode())
		assert.Contains(t, st.GetMessage(), "missing-interceptor")
	})

	t.Run("registers workflow with configured converter, interceptor, and storage", func(t *testing.T) {
		t.Parallel()

		p := &Plugin{
			log:    slog.New(slog.DiscardHandler),
			config: &Config{Interceptors: []string{"custom"}},
			temporal: &temporal{
				dataConverter: converter.GetDefaultDataConverter(),
				interceptors: map[string]api.Interceptor{
					"custom": stubWorkerInterceptorPlugin{name: "custom"},
				},
				externalStorage: converter.ExternalStorage{
					Drivers: []converter.StorageDriver{stubStorageDriver{name: "stub"}},
				},
			},
		}
		p.temporal.rrWorkflowDef.Store(aggregatedpool.NewWorkflowDefinition(nil, nil, nil, slog.New(slog.DiscardHandler)))
		r := p.RPC().(*rpc)

		replayer, st := r.newReplayer("TestWorkflow")
		require.Nil(t, st)
		require.NotNil(t, replayer)
	})
}

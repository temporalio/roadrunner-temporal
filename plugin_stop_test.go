package rrtemporal

import (
	"bytes"
	"context"
	stderr "errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	protoApi "github.com/roadrunner-server/api-go/v6/temporal/v1"
	"github.com/roadrunner-server/events"
	"github.com/roadrunner-server/pool/v2/fsm"
	"github.com/roadrunner-server/pool/v2/payload"
	"github.com/roadrunner-server/pool/v2/pool"
	"github.com/roadrunner-server/pool/v2/pool/static_pool"
	poolworker "github.com/roadrunner-server/pool/v2/worker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/temporalio/roadrunner-temporal/v6/aggregatedpool"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/worker"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
)

const stopTestTimeout = 5 * time.Second

type blockingWorker struct {
	worker.Worker

	stopping chan struct{}
	release  chan struct{}
}

func (b *blockingWorker) Stop() {
	close(b.stopping)
	<-b.release
}

type drainingPlugin struct {
	plugin  *Plugin
	release func()
	stopped chan error
}

// startDraining leaves Stop blocked inside the worker drain, which is where
// heartbeats from still-running activities arrive.
func startDraining(t *testing.T) *drainingPlugin {
	t.Helper()

	w := &blockingWorker{
		stopping: make(chan struct{}),
		release:  make(chan struct{}),
	}

	p := &Plugin{
		log:    slog.New(slog.DiscardHandler),
		stopCh: make(chan struct{}),
		temporal: &temporal{
			activities: map[string]*internal.ActivityInfo{},
			workflows:  map[string]*internal.WorkflowInfo{},
			workers:    []worker.Worker{w},
		},
	}
	p.eventBus, p.id = events.NewEventBus()

	release := sync.OnceFunc(func() { close(w.release) })
	t.Cleanup(release)

	stopped := make(chan error, 1)
	go func() { stopped <- p.Stop(context.Background()) }()

	select {
	case <-w.stopping:
	case <-time.After(stopTestTimeout):
		require.FailNow(t, "Stop did not reach the worker drain")
	}

	return &drainingPlugin{plugin: p, release: release, stopped: stopped}
}

func (d *drainingPlugin) finish(t *testing.T) {
	t.Helper()

	d.release()

	select {
	case err := <-d.stopped:
		require.NoError(t, err)
	case <-time.After(stopTestTimeout):
		require.FailNow(t, "Stop did not return after the drain finished")
	}
}

func TestDefinitionsAreReadableWhileStopping(t *testing.T) {
	d := startDraining(t)

	done := make(chan struct{})
	go func() {
		d.plugin.getActDef()
		d.plugin.getWfDef()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(stopTestTimeout):
		require.FailNow(t, "reading the activity definition blocked while the plugin was stopping")
	}

	d.finish(t)
}

func TestRPCsDoNotBlockWhileStopping(t *testing.T) {
	d := startDraining(t)
	d.plugin.temporal.rrActivityDef.Store(aggregatedpool.NewActivityDefinition(nil, nil, slog.New(slog.DiscardHandler), false))

	rpcServer := d.plugin.RPC().(*rpc)

	done := make(chan struct{})
	go func() {
		defer close(done)

		var hbResp RecordHeartbeatResponse
		hbErr := rpcServer.RecordActivityHeartbeat(RecordHeartbeatRequest{
			TaskToken: []byte("missing-token"),
		}, &hbResp)
		assert.ErrorContains(t, hbErr, "heartbeat on non running activity")

		replayResp := &protoApi.ReplayResponse{}
		replayErr := rpcServer.ReplayWorkflow(&protoApi.ReplayRequest{
			WorkflowType: &commonpb.WorkflowType{Name: "TestWorkflow"},
			WorkflowExecution: &commonpb.WorkflowExecution{
				WorkflowId: "wf-1",
				RunId:      "run-1",
			},
		}, replayResp)
		assert.NoError(t, replayErr)
		assert.Equal(t, int32(codes.Internal), replayResp.GetStatus().GetCode())
	}()

	select {
	case <-done:
	case <-time.After(stopTestTimeout):
		require.FailNow(t, "RPC calls blocked while the plugin was stopping")
	}

	d.finish(t)
}

func TestStopIsIdempotentAndBlocksReset(t *testing.T) {
	p := &Plugin{
		log:      slog.New(slog.DiscardHandler),
		stopCh:   make(chan struct{}),
		wfP:      newStatusTestPool(t, fsm.StateReady),
		actP:     newStatusTestPool(t, fsm.StateReady),
		temporal: &temporal{},
	}
	p.eventBus, p.id = events.NewEventBus()

	require.NoError(t, p.Stop(t.Context()))
	require.NoError(t, p.Stop(t.Context()))

	err := p.Reset()
	require.ErrorContains(t, err, "plugin is stopped")
}

func TestStopTimeoutDoesNotRaceWithPluginFields(t *testing.T) {
	w := &blockingWorker{
		stopping: make(chan struct{}),
		release:  make(chan struct{}),
	}
	release := sync.OnceFunc(func() { close(w.release) })
	t.Cleanup(release)

	p := &Plugin{
		log:    slog.New(slog.DiscardHandler),
		stopCh: make(chan struct{}),
		temporal: &temporal{
			workers: []worker.Worker{w},
		},
	}
	p.eventBus, p.id = events.NewEventBus()

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	err := p.Stop(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// Plugin fields are already detached, so subsequent readers and Stop calls do not race.
	require.NoError(t, p.Stop(t.Context()))
	assert.Empty(t, p.Workers())
	require.ErrorContains(t, p.Reset(), "plugin is stopped")

	release()
}

type failingWorkflowPoolServer struct {
	t           *testing.T
	createdActP *static_pool.Pool
	wfPoolErr   error
}

func (s *failingWorkflowPoolServer) NewPool(_ context.Context, _ *pool.Config, _ map[string]string, _ *slog.Logger) (*static_pool.Pool, error) {
	return nil, s.wfPoolErr
}

func (s *failingWorkflowPoolServer) NewPoolWithOptions(_ context.Context, _ *pool.Config, _ map[string]string, _ *slog.Logger, _ ...static_pool.Options) (*static_pool.Pool, error) {
	s.createdActP = newStatusTestPool(s.t, fsm.StateReady)
	return s.createdActP, nil
}

func TestInitPool_DestroysActivityPoolOnWorkflowPoolFailure(t *testing.T) {
	cfg := &Config{}
	require.NoError(t, cfg.InitDefault())

	srv := &failingWorkflowPoolServer{
		t:         t,
		wfPoolErr: stderr.New("workflow pool spawn failed"),
	}

	p := &Plugin{
		config: cfg,
		log:    slog.New(slog.DiscardHandler),
		server: srv,
		temporal: &temporal{
			dataConverters: make(map[string]converter.PayloadConverter),
		},
	}

	err := p.initPool()
	require.ErrorIs(t, err, srv.wfPoolErr)
	require.NotNil(t, srv.createdActP)
	assert.Empty(t, srv.createdActP.Workers(), "activity pool workers must be destroyed on partial initPool failure")
	assert.Nil(t, p.actP)
	assert.Nil(t, p.wfP)
}

func TestHandleWorkerStoppedEvent_ExactPIDMatch(t *testing.T) {
	var logs bytes.Buffer
	p := &Plugin{
		log:      slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		temporal: &temporal{},
	}
	p.wwPID.Store(12)

	// PID 123 contains "12" as a substring, so it must not trigger a workflow reset.
	ev := events.NewEvent(events.EventWorkerStopped, "worker_watcher", "process exited, pid: 123")
	require.NoError(t, p.handleWorkerStoppedEvent(ev))
	assert.Contains(t, logs.String(), "activity worker stopped")
}

func TestWorkersManager_RejectsDisabledAndStopped(t *testing.T) {
	t.Run("disabled activity workers", func(t *testing.T) {
		p := &Plugin{
			config: &Config{DisableActivityWorkers: true},
			actP:   newStatusTestPool(t, fsm.StateReady),
		}

		require.ErrorContains(t, p.AddWorker(), "activity workers are disabled")
		require.ErrorContains(t, p.RemoveWorker(t.Context()), "activity workers are disabled")
	})

	t.Run("stopped plugin", func(t *testing.T) {
		p := &Plugin{
			stopped: true,
			actP:    newStatusTestPool(t, fsm.StateReady),
		}

		require.ErrorContains(t, p.AddWorker(), "plugin is stopped")
		require.ErrorContains(t, p.RemoveWorker(t.Context()), "plugin is stopped")
	})
}

func TestRewriteNameAndVersion_DoesNotMutateCallerMetadata(t *testing.T) {
	interceptor := rewriteNameAndVersion("2.15.0")

	ctx := metadata.NewOutgoingContext(t.Context(), metadata.Pairs(
		clientNameHeaderName, "temporal-go",
		clientVersionHeaderName, "1.53.0",
		"x-custom", "keep",
	))
	storedMD, ok := metadata.FromOutgoingContext(ctx)
	require.True(t, ok)

	var seenMD metadata.MD
	err := interceptor(ctx, "/test/Method", nil, nil, nil, func(callCtx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
		seenMD, _ = metadata.FromOutgoingContext(callCtx)
		return nil
	})
	require.NoError(t, err)

	assert.Equal(t, []string{clientNameHeaderValue}, seenMD.Get(clientNameHeaderName))
	assert.Equal(t, []string{"2.15.0"}, seenMD.Get(clientVersionHeaderName))
	assert.Equal(t, []string{"keep"}, seenMD.Get("x-custom"))

	assert.Equal(t, []string{"temporal-go"}, storedMD.Get(clientNameHeaderName))
	assert.Equal(t, []string{"1.53.0"}, storedMD.Get(clientVersionHeaderName))
}

type stubWorkerInfoCodec struct{}

func (stubWorkerInfoCodec) Encode(_ *internal.Context, _ *payload.Payload, _ ...*internal.Message) error {
	return nil
}

func (stubWorkerInfoCodec) Decode(_ *payload.Payload, _ *[]*internal.Message) error { return nil }

func (stubWorkerInfoCodec) DecodeWorkerInfo(_ *payload.Payload, _ *[]*internal.WorkerInfo) error {
	return nil
}

type stubWorkerInfoPool struct {
	exec func() (chan *static_pool.PExec, error)
}

func (s stubWorkerInfoPool) Workers() []*poolworker.Process     { return nil }
func (s stubWorkerInfoPool) RemoveWorker(context.Context) error { return nil }
func (s stubWorkerInfoPool) AddWorker() error                   { return nil }
func (s stubWorkerInfoPool) QueueSize() uint64                  { return 0 }
func (s stubWorkerInfoPool) Reset(context.Context) error        { return nil }
func (s stubWorkerInfoPool) Exec(context.Context, *payload.Payload, chan struct{}) (chan *static_pool.PExec, error) {
	return s.exec()
}

func TestWorkerInfo_ClosedChannelAndNilPayload(t *testing.T) {
	t.Run("closed empty channel", func(t *testing.T) {
		p := stubWorkerInfoPool{
			exec: func() (chan *static_pool.PExec, error) {
				ch := make(chan *static_pool.PExec)
				close(ch)
				return ch, nil
			},
		}

		_, err := WorkerInfo(stubWorkerInfoCodec{}, p, "2026.1.0", 42)
		require.ErrorContains(t, err, "worker empty response")
	})

	t.Run("nil payload inside response", func(t *testing.T) {
		p := stubWorkerInfoPool{
			exec: func() (chan *static_pool.PExec, error) {
				ch := make(chan *static_pool.PExec, 1)
				ch <- &static_pool.PExec{}
				return ch, nil
			},
		}

		_, err := WorkerInfo(stubWorkerInfoCodec{}, p, "2026.1.0", 42)
		require.ErrorContains(t, err, "worker empty response")
	})
}

func TestResetDoesNotBlockReadersAndCancelsOnStop(t *testing.T) {
	w := &blockingWorker{
		stopping: make(chan struct{}),
		release:  make(chan struct{}),
	}
	release := sync.OnceFunc(func() { close(w.release) })
	t.Cleanup(release)

	p := &Plugin{
		log:    slog.New(slog.DiscardHandler),
		stopCh: make(chan struct{}),
		wfP:    newStatusTestPool(t, fsm.StateReady),
		actP:   newStatusTestPool(t, fsm.StateReady),
		temporal: &temporal{
			activities: map[string]*internal.ActivityInfo{"act": {}},
			workflows:  map[string]*internal.WorkflowInfo{"wf": {}},
			workers:    []worker.Worker{w},
		},
	}
	p.eventBus, p.id = events.NewEventBus()

	resetDone := make(chan error, 1)
	go func() {
		resetDone <- p.Reset()
	}()

	select {
	case <-w.stopping:
	case <-time.After(stopTestTimeout):
		require.FailNow(t, "Reset did not reach worker stop")
	}

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		assert.Len(t, p.Workers(), 2)

		st, err := p.Status()
		assert.NoError(t, err)
		assert.Equal(t, 200, st.Code)

		rd, err := p.Ready()
		assert.NoError(t, err)
		assert.Equal(t, 200, rd.Code)

		var wfNames []string
		assert.NoError(t, p.RPC().(*rpc).GetWorkflowNames(true, &wfNames))
		assert.Equal(t, []string{"wf"}, wfNames)
	}()

	select {
	case <-readDone:
	case <-time.After(stopTestTimeout):
		require.FailNow(t, "read-only callers blocked while Reset stopped workers")
	}

	stopCh := p.stopCh

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- p.Stop(t.Context())
	}()

	select {
	case <-stopCh:
	case <-time.After(stopTestTimeout):
		require.FailNow(t, "Stop did not close stopCh")
	}

	// Releasing the worker lets Reset observe stopCh and exit so Stop destroys the pools cleanly.
	release()

	select {
	case err := <-resetDone:
		require.ErrorContains(t, err, "plugin is stopped")
	case <-time.After(stopTestTimeout):
		require.FailNow(t, "Reset did not exit after Stop")
	}

	select {
	case err := <-stopDone:
		require.NoError(t, err)
	case <-time.After(stopTestTimeout):
		require.FailNow(t, "Stop did not complete after Reset exited")
	}
}

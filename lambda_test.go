package rrtemporal

import (
	"bytes"
	"context"
	stderr "errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roadrunner-server/events"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	"go.temporal.io/sdk/worker"
)

func TestConfigInitDefault_Lambda(t *testing.T) {
	cases := []struct {
		name   string
		lambda Lambda
		err    string
	}{
		{
			name:   "negative graceful timeout with omitted shutdown buffer",
			lambda: Lambda{GracefulTimeout: -2 * time.Second},
			err:    "temporal.lambda.graceful_timeout must not be negative",
		},
		{
			name:   "negative graceful timeout with negative shutdown buffer",
			lambda: Lambda{GracefulTimeout: -5 * time.Second, ShutdownBuffer: -1 * time.Second},
			err:    "temporal.lambda.graceful_timeout must not be negative",
		},
		{
			name:   "negative shutdown buffer with default graceful timeout",
			lambda: Lambda{ShutdownBuffer: -1 * time.Second},
			err:    "temporal.lambda.shutdown_buffer must not be negative",
		},
		{
			name:   "shutdown buffer equal to graceful timeout",
			lambda: Lambda{GracefulTimeout: 5 * time.Second, ShutdownBuffer: 5 * time.Second},
			err:    "temporal.lambda.shutdown_buffer (5s) must exceed temporal.lambda.graceful_timeout (5s)",
		},
		{
			name:   "shutdown buffer smaller than graceful timeout",
			lambda: Lambda{GracefulTimeout: 6 * time.Second, ShutdownBuffer: 4 * time.Second},
			err:    "temporal.lambda.shutdown_buffer (4s) must exceed temporal.lambda.graceful_timeout (6s)",
		},
		{
			name:   "shutdown buffer smaller than default graceful timeout",
			lambda: Lambda{ShutdownBuffer: 4 * time.Second},
			err:    "temporal.lambda.shutdown_buffer (4s) must exceed temporal.lambda.graceful_timeout (5s)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Lambda: tc.lambda}

			err := cfg.InitDefault()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.err)
		})
	}
}

func TestConfigInitDefault_LambdaValid(t *testing.T) {
	cases := []struct {
		name             string
		lambda           Lambda
		expectedGraceful time.Duration
		expectedBuffer   time.Duration
	}{
		{
			name:             "all defaults",
			lambda:           Lambda{},
			expectedGraceful: 5 * time.Second,
			expectedBuffer:   6 * time.Second,
		},
		{
			name:             "custom graceful timeout derives shutdown buffer",
			lambda:           Lambda{GracefulTimeout: 10 * time.Second},
			expectedGraceful: 10 * time.Second,
			expectedBuffer:   11 * time.Second,
		},
		{
			name:             "explicit valid pair",
			lambda:           Lambda{GracefulTimeout: 3 * time.Second, ShutdownBuffer: 8 * time.Second},
			expectedGraceful: 3 * time.Second,
			expectedBuffer:   8 * time.Second,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Lambda: tc.lambda}

			require.NoError(t, cfg.InitDefault())
			assert.Equal(t, tc.expectedGraceful, cfg.Lambda.GracefulTimeout)
			assert.Equal(t, tc.expectedBuffer, cfg.Lambda.ShutdownBuffer)
		})
	}
}

type stubTemporalWorker struct {
	worker.Worker
	startErr error
	onStop   func()
	started  atomic.Int32
	stopped  atomic.Int32
}

func (w *stubTemporalWorker) Start() error {
	w.started.Add(1)
	return w.startErr
}

func (w *stubTemporalWorker) Stop() {
	w.stopped.Add(1)
	if w.onStop != nil {
		w.onStop()
	}
}

func TestCloneWorkerInfo(t *testing.T) {
	const graceful = 5 * time.Second

	cases := []struct {
		name       string
		timeout    time.Duration
		expected   time.Duration
		expectWarn bool
	}{
		{
			name:       "zero stop timeout uses graceful timeout",
			timeout:    0,
			expected:   graceful,
			expectWarn: false,
		},
		{
			name:       "negative stop timeout uses graceful timeout",
			timeout:    -2 * time.Second,
			expected:   graceful,
			expectWarn: false,
		},
		{
			name:       "smaller positive stop timeout is kept",
			timeout:    2 * time.Second,
			expected:   2 * time.Second,
			expectWarn: false,
		},
		{
			name:       "equal stop timeout is kept",
			timeout:    graceful,
			expected:   graceful,
			expectWarn: false,
		},
		{
			name:       "larger stop timeout is clamped to graceful timeout",
			timeout:    10 * time.Second,
			expected:   graceful,
			expectWarn: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logs, nil))

			source := []*internal.WorkerInfo{
				{
					TaskQueue: "default",
					Options: worker.Options{
						WorkerStopTimeout: tc.timeout,
					},
				},
			}

			cloned := cloneWorkerInfo(source, graceful, log)

			require.Len(t, cloned, 1)
			assert.Equal(t, tc.expected, cloned[0].Options.WorkerStopTimeout)
			assert.Nil(t, cloned[0].Options.Interceptors)
			assert.Equal(t, tc.timeout, source[0].Options.WorkerStopTimeout)

			if tc.expectWarn {
				assert.Contains(t, logs.String(), "clamping worker stop timeout to lambda graceful_timeout")
			} else {
				assert.Empty(t, logs.String())
			}
		})
	}
}

func TestStopTemporalWorkersLocked_Concurrent(t *testing.T) {
	secondEntered := make(chan struct{})
	firstBlocked := make(chan struct{})

	w1 := &stubTemporalWorker{
		onStop: func() {
			close(firstBlocked)
			select {
			case <-secondEntered:
			case <-time.After(500 * time.Millisecond):
				t.Error("second worker did not enter Stop concurrently with first worker")
			}
		},
	}
	w2 := &stubTemporalWorker{
		onStop: func() {
			<-firstBlocked
			close(secondEntered)
		},
	}

	p := &Plugin{
		temporal: &temporal{
			workers: []worker.Worker{w1, w2},
		},
	}

	p.mu.Lock()
	p.stopTemporalWorkersLocked()
	p.mu.Unlock()

	assert.Equal(t, int32(1), w1.stopped.Load())
	assert.Equal(t, int32(1), w2.stopped.Load())
	assert.Nil(t, p.temporal.workers)
}

func TestStartWorkerSlice(t *testing.T) {
	startErr := stderr.New("start failed")

	cases := []struct {
		name            string
		failIndex       int
		workerCount     int
		expectedStarted []int32
		expectedStopped []int32
		expectErr       bool
	}{
		{
			name:            "all workers start without stopping",
			failIndex:       -1,
			workerCount:     2,
			expectedStarted: []int32{1, 1},
			expectedStopped: []int32{0, 0},
			expectErr:       false,
		},
		{
			name:            "first worker fails and stops all created workers",
			failIndex:       0,
			workerCount:     2,
			expectedStarted: []int32{1, 0},
			expectedStopped: []int32{1, 1},
			expectErr:       true,
		},
		{
			name:            "second worker fails and stops already-started and remaining workers",
			failIndex:       1,
			workerCount:     3,
			expectedStarted: []int32{1, 1, 0},
			expectedStopped: []int32{1, 1, 1},
			expectErr:       true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubs := make([]*stubTemporalWorker, tc.workerCount)
			workers := make([]worker.Worker, tc.workerCount)
			for i := range tc.workerCount {
				stubs[i] = &stubTemporalWorker{}
				if i == tc.failIndex {
					stubs[i].startErr = startErr
				}
				workers[i] = stubs[i]
			}

			err := startWorkerSlice(workers)
			if tc.expectErr {
				require.ErrorIs(t, err, startErr)
			} else {
				require.NoError(t, err)
			}

			for i := range tc.workerCount {
				assert.Equal(t, tc.expectedStarted[i], stubs[i].started.Load(), "worker %d start count", i)
				assert.Equal(t, tc.expectedStopped[i], stubs[i].stopped.Load(), "worker %d stop count", i)
			}
		})
	}
}

func TestHandleInvocation(t *testing.T) {
	cfg := &Config{}
	require.NoError(t, cfg.InitDefault())

	cases := []struct {
		name    string
		stopped bool
		makeCtx func(t *testing.T) context.Context
		err     string
	}{
		{
			name: "missing deadline",
			makeCtx: func(t *testing.T) context.Context {
				return t.Context()
			},
			err: "did not provide an invocation deadline",
		},
		{
			name: "insufficient invocation time",
			makeCtx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(cfg.Lambda.ShutdownBuffer+500*time.Millisecond))
				t.Cleanup(cancel)
				return ctx
			},
			err: "insufficient invocation time",
		},
		{
			name:    "stopped plugin refuses invocation",
			stopped: true,
			makeCtx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(cfg.Lambda.ShutdownBuffer+5*time.Second))
				t.Cleanup(cancel)
				return ctx
			},
			err: "plugin is stopped",
		},
		{
			name: "already canceled context returns error",
			makeCtx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(cfg.Lambda.ShutdownBuffer+5*time.Second))
				cancel()
				return ctx
			},
			err: "context canceled",
		},
		{
			name: "context canceled during active wait wakes immediately and returns error",
			makeCtx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(cfg.Lambda.ShutdownBuffer+30*time.Second))
				go func() {
					time.Sleep(50 * time.Millisecond)
					cancel()
				}()
				return ctx
			},
			err: "context canceled",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &Plugin{
				config:   cfg,
				log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
				temporal: &temporal{},
				stopped:  tc.stopped,
			}

			started := time.Now()
			err := p.handleInvocation(tc.makeCtx(t))

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.err)
			assert.Less(t, time.Since(started), 2*time.Second)
		})
	}
}

func TestHandleInvocation_SerializesConcurrentCalls(t *testing.T) {
	cfg := &Config{
		Lambda: Lambda{
			GracefulTimeout: 100 * time.Millisecond,
			ShutdownBuffer:  200 * time.Millisecond,
		},
	}
	require.NoError(t, cfg.InitDefault())

	p := &Plugin{
		config:   cfg,
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		temporal: &temporal{},
	}

	// Hold the first invocation open until released so the second call must block on invocationMu.
	ctx1, cancel1 := context.WithDeadline(t.Context(), time.Now().Add(30*time.Second))
	defer cancel1()

	err1Ch := make(chan error, 1)
	go func() {
		err1Ch <- p.handleInvocation(ctx1)
	}()

	require.Eventually(t, func() bool {
		p.mu.RLock()
		defer p.mu.RUnlock()
		return p.inInvocation
	}, time.Second, 5*time.Millisecond)

	ctx2, cancel2 := context.WithDeadline(t.Context(), time.Now().Add(30*time.Second))
	defer cancel2()

	err2Ch := make(chan error, 1)
	go func() {
		err2Ch <- p.handleInvocation(ctx2)
	}()

	select {
	case err := <-err2Ch:
		t.Fatalf("second invocation finished before first ended: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	cancel1()
	require.Error(t, <-err1Ch)

	cancel2()
	require.Error(t, <-err2Ch)
}

func TestHandleWorkerStoppedEvent_Lambda(t *testing.T) {
	cases := []struct {
		name          string
		wwPID         int64
		message       string
		activeWorkers bool
		expectLog     string
	}{
		{
			name:          "workflow worker stopped during invocation keeps active workers polling",
			wwPID:         1234,
			message:       "process exited, pid: 1234",
			activeWorkers: true,
			expectLog:     "workflow worker stopped during invocation, purging sticky cache",
		},
		{
			name:          "workflow worker stopped between invocations leaves workers nil",
			wwPID:         1234,
			message:       "process exited, pid: 1234",
			activeWorkers: false,
			expectLog:     "workflow worker stopped between invocations, updated workflow worker pid",
		},
		{
			name:          "activity worker stopped does not stop active workers",
			wwPID:         1234,
			message:       "process exited, pid: 5678",
			activeWorkers: true,
			expectLog:     "activity worker stopped, replaced by the pool",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

			p := &Plugin{
				log:        log,
				lambdaMode: true,
				temporal:   &temporal{},
			}
			p.wwPID.Store(tc.wwPID)

			var active *stubTemporalWorker
			if tc.activeWorkers {
				active = &stubTemporalWorker{}
				p.temporal.workers = []worker.Worker{active}
			}

			ev := events.NewEvent(events.EventWorkerStopped, pluginName, tc.message)
			require.NoError(t, p.handleWorkerStoppedEvent(ev))

			if tc.activeWorkers {
				assert.Equal(t, int32(0), active.stopped.Load())
				assert.Len(t, p.temporal.workers, 1)
			} else {
				assert.Nil(t, p.temporal.workers)
			}

			assert.Contains(t, logs.String(), tc.expectLog)
		})
	}
}

package rrtemporal

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/roadrunner-server/goridge/v4/pkg/frame"
	"github.com/roadrunner-server/pool/v2/fsm"
	"github.com/roadrunner-server/pool/v2/pool"
	"github.com/roadrunner-server/pool/v2/pool/static_pool"
	"github.com/roadrunner-server/pool/v2/worker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_STATUS_HELPER") != "1" {
		return
	}

	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

type noopRelay struct {
	onSend func()
}

func (r noopRelay) Send(*frame.Frame) error {
	if r.onSend != nil {
		r.onSend()
	}

	return nil
}
func (noopRelay) Receive(*frame.Frame) error { return io.EOF }
func (noopRelay) Close() error               { return nil }

type statusTestFactory struct {
	state    int64
	mu       sync.Mutex
	cleanups []func()
}

func (f *statusTestFactory) SpawnWorkerWithContext(ctx context.Context, _ *exec.Cmd, opts ...worker.Options) (*worker.Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Keep the helper process independent from the short-lived allocator context.
	cmdCtx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(cmdCtx, os.Args[0], "-test.run=^TestHelperProcess$") //nolint:gosec // Re-executes the test binary helper.
	cmd.Env = append(os.Environ(), "GO_WANT_STATUS_HELPER=1")

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}

	w, err := worker.InitBaseWorker(cmd, opts...)
	if err != nil {
		_ = stdin.Close()
		cancel()
		return nil, err
	}

	closeStdin := sync.OnceFunc(func() {
		_ = stdin.Close()
	})
	w.AttachRelay(noopRelay{onSend: closeStdin})
	if err := w.Start(); err != nil {
		closeStdin()
		cancel()
		return nil, err
	}

	switch f.state {
	case fsm.StateReady:
		w.State().Transition(fsm.StateReady)
	case fsm.StateWorking:
		w.State().Transition(fsm.StateReady)
		w.State().Transition(fsm.StateWorking)
	}

	f.mu.Lock()
	f.cleanups = append(f.cleanups, func() {
		closeStdin()
		cancel()
	})
	f.mu.Unlock()

	return w, nil
}

func (f *statusTestFactory) Close() error { return nil }

func (f *statusTestFactory) cleanup() {
	f.mu.Lock()
	cleanups := f.cleanups
	f.cleanups = nil
	f.mu.Unlock()

	for _, fn := range cleanups {
		fn()
	}
}

func newStatusTestPool(t *testing.T, state int64) *static_pool.Pool {
	t.Helper()

	factory := &statusTestFactory{state: state}

	sp, err := static_pool.NewPool(
		t.Context(),
		func([]string) *exec.Cmd { return exec.CommandContext(t.Context(), os.Args[0]) }, //nolint:gosec // Re-executes the test binary helper.
		factory,
		&pool.Config{
			NumWorkers:     1,
			DestroyTimeout: 2 * time.Second,
		},
		slog.New(slog.DiscardHandler),
	)
	require.NoError(t, err)

	t.Cleanup(func() {
		destroyCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		sp.Destroy(destroyCtx)
		factory.cleanup()
	})

	return sp
}

func TestPluginStatusAndReady(t *testing.T) {
	tests := []struct {
		name       string
		plugin     func(t *testing.T) *Plugin
		statusCode int
		readyCode  int
	}{
		{
			name:       "nil config and pools",
			plugin:     func(*testing.T) *Plugin { return &Plugin{} },
			statusCode: http.StatusServiceUnavailable,
			readyCode:  http.StatusServiceUnavailable,
		},
		{
			name:       "nil pools with activity workers enabled",
			plugin:     func(*testing.T) *Plugin { return &Plugin{config: &Config{}} },
			statusCode: http.StatusServiceUnavailable,
			readyCode:  http.StatusServiceUnavailable,
		},
		{
			name:       "nil pools with activity workers disabled",
			plugin:     func(*testing.T) *Plugin { return &Plugin{config: &Config{DisableActivityWorkers: true}} },
			statusCode: http.StatusServiceUnavailable,
			readyCode:  http.StatusServiceUnavailable,
		},
		{
			name: "inactive activity worker",
			plugin: func(t *testing.T) *Plugin {
				return &Plugin{
					config: &Config{},
					actP:   newStatusTestPool(t, fsm.StateInactive),
				}
			},
			statusCode: http.StatusServiceUnavailable,
			readyCode:  http.StatusServiceUnavailable,
		},
		{
			name: "ready activity worker",
			plugin: func(t *testing.T) *Plugin {
				return &Plugin{
					config: &Config{},
					actP:   newStatusTestPool(t, fsm.StateReady),
				}
			},
			statusCode: http.StatusOK,
			readyCode:  http.StatusOK,
		},
		{
			name: "working activity worker",
			plugin: func(t *testing.T) *Plugin {
				return &Plugin{
					config: &Config{},
					actP:   newStatusTestPool(t, fsm.StateWorking),
				}
			},
			statusCode: http.StatusOK,
			readyCode:  http.StatusServiceUnavailable,
		},
		{
			name: "ready workflow worker with activity workers disabled",
			plugin: func(t *testing.T) *Plugin {
				return &Plugin{
					config: &Config{DisableActivityWorkers: true},
					wfP:    newStatusTestPool(t, fsm.StateReady),
				}
			},
			statusCode: http.StatusOK,
			readyCode:  http.StatusOK,
		},
		{
			name: "working workflow worker with activity workers disabled",
			plugin: func(t *testing.T) *Plugin {
				return &Plugin{
					config: &Config{DisableActivityWorkers: true},
					wfP:    newStatusTestPool(t, fsm.StateWorking),
				}
			},
			statusCode: http.StatusOK,
			readyCode:  http.StatusServiceUnavailable,
		},
		{
			name: "inactive workflow worker with activity workers disabled and nil activity pool",
			plugin: func(t *testing.T) *Plugin {
				return &Plugin{
					config: &Config{DisableActivityWorkers: true},
					wfP:    newStatusTestPool(t, fsm.StateInactive),
				}
			},
			statusCode: http.StatusServiceUnavailable,
			readyCode:  http.StatusServiceUnavailable,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := tt.plugin(t)

			st, err := p.Status()
			require.NoError(t, err)
			assert.Equal(t, tt.statusCode, st.Code)

			rd, err := p.Ready()
			require.NoError(t, err)
			assert.Equal(t, tt.readyCode, rd.Code)
		})
	}
}

func TestPluginWorkers(t *testing.T) {
	tests := []struct {
		name    string
		plugin  func(t *testing.T) *Plugin
		wantLen int
	}{
		{
			name:    "nil pools",
			plugin:  func(*testing.T) *Plugin { return &Plugin{log: slog.New(slog.DiscardHandler)} },
			wantLen: 0,
		},
		{
			name: "only workflow pool initialized",
			plugin: func(t *testing.T) *Plugin {
				return &Plugin{
					wfP: newStatusTestPool(t, fsm.StateReady),
					log: slog.New(slog.DiscardHandler),
				}
			},
			wantLen: 1,
		},
		{
			name: "only activity pool initialized",
			plugin: func(t *testing.T) *Plugin {
				return &Plugin{
					actP: newStatusTestPool(t, fsm.StateReady),
					log:  slog.New(slog.DiscardHandler),
				}
			},
			wantLen: 1,
		},
		{
			name: "both pools initialized",
			plugin: func(t *testing.T) *Plugin {
				return &Plugin{
					wfP:  newStatusTestPool(t, fsm.StateReady),
					actP: newStatusTestPool(t, fsm.StateWorking),
					log:  slog.New(slog.DiscardHandler),
				}
			},
			wantLen: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := tt.plugin(t)
			workers := p.Workers()
			if tt.wantLen == 0 {
				require.Empty(t, workers)
				return
			}

			require.Len(t, workers, tt.wantLen)
		})
	}
}

func TestPluginNilPoolControls(t *testing.T) {
	tests := []struct {
		name string
		call func(t *testing.T) error
	}{
		{
			name: "AddWorker with nil activity pool",
			call: func(*testing.T) error {
				return (&Plugin{}).AddWorker()
			},
		},
		{
			name: "RemoveWorker with nil activity pool",
			call: func(t *testing.T) error {
				return (&Plugin{}).RemoveWorker(t.Context())
			},
		},
		{
			name: "Reset with nil pools",
			call: func(*testing.T) error {
				return (&Plugin{log: slog.New(slog.DiscardHandler)}).Reset()
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.call(t)
			require.ErrorContains(t, err, "worker pool is not initialized")
		})
	}
}

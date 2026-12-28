package helpers

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	mocklogger "tests/mock"

	configImpl "github.com/roadrunner-server/config/v6"
	"github.com/roadrunner-server/endure/v2"
	"github.com/roadrunner-server/informer/v6"
	"github.com/roadrunner-server/logger/v6"
	"github.com/roadrunner-server/resetter/v6"
	"github.com/roadrunner-server/rpc/v6"
	"github.com/roadrunner-server/server/v6"
	"github.com/roadrunner-server/status/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	roadrunnerTemporal "github.com/temporalio/roadrunner-temporal/v6"
	"github.com/temporalio/roadrunner-temporal/v6/dataconverter"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/history/v1"
	temporalClient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	sdklog "go.temporal.io/sdk/log"
)

const (
	rrVersion string = "2025.1.11"
)

type Configurer interface {
	// UnmarshalKey unmarshals a single configuration key into out.
	UnmarshalKey(name string, out any) error
	// Has reports whether a configuration section exists.
	Has(name string) bool
}

// TestServer holds a connected Temporal client and an idempotent container stop function.
type TestServer struct {
	Client temporalClient.Client
	Stop   func()
}

// InitContainer registers and initializes the RoadRunner container with the base and extra plugins.
func InitContainer(cfgPath string, plugins ...any) (*endure.Endure, error) {
	container := endure.New(slog.LevelDebug, endure.GracefulShutdownTimeout(time.Minute))

	cfg := &configImpl.Plugin{
		Timeout: time.Minute,
		Path:    cfgPath,
		Version: rrVersion,
	}

	err := container.RegisterAll(append([]any{
		cfg,
		&roadrunnerTemporal.Plugin{},
		&resetter.Plugin{},
		&informer.Plugin{},
		&server.Plugin{},
		&rpc.Plugin{},
	}, plugins...)...)
	if err != nil {
		return nil, err
	}

	if err := container.Init(); err != nil {
		return nil, err
	}

	return container, nil
}

// NewTestServer starts RoadRunner with logger and status plugins and dials Temporal without TLS.
func NewTestServer(t *testing.T, configPath string) *TestServer {
	t.Helper()

	stop := startContainer(t, configPath, &logger.Plugin{}, &status.Plugin{})
	return dial(t, temporalClient.ConnectionOptions{}, stop)
}

// NewTestServerTLS starts RoadRunner and dials Temporal with the test mTLS client certificates.
func NewTestServerTLS(t *testing.T, configPath string) *TestServer {
	t.Helper()

	stop := startContainer(t, configPath, &logger.Plugin{})

	cert, err := tls.LoadX509KeyPair("../env/temporal_tls/certs/client.pem", "../env/temporal_tls/certs/client.key")
	require.NoError(t, err)

	certPool, err := x509.SystemCertPool()
	require.NoError(t, err)

	if certPool == nil {
		certPool = x509.NewCertPool()
	}

	rca, err := os.ReadFile("../env/temporal_tls/certs/ca.cert")
	require.NoError(t, err)

	if ok := certPool.AppendCertsFromPEM(rca); !ok {
		t.Fatal("appendCertsFromPEM")
	}

	return dial(t, temporalClient.ConnectionOptions{
		TLS: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
			RootCAs:      certPool,
			ServerName:   "tls-sample",
		},
	}, stop)
}

// NewTestServerWithPlugins starts RoadRunner with logger and extra plugins and dials Temporal.
func NewTestServerWithPlugins(t *testing.T, configPath string, plugins ...any) *TestServer {
	t.Helper()

	stop := startContainer(t, configPath, append([]any{&logger.Plugin{}}, plugins...)...)
	return dial(t, temporalClient.ConnectionOptions{}, stop)
}

// NewTestServerWithOtelInterceptor starts RoadRunner with an in-memory OpenTelemetry interceptor.
func NewTestServerWithOtelInterceptor(t *testing.T) (*TestServer, *InMemoryOtelInterceptorPlugin) {
	t.Helper()

	otelPlugin := NewInMemoryOtelInterceptorPlugin(t)
	stop := startContainer(t, "../configs/.rr-proto.yaml", &logger.Plugin{}, otelPlugin)
	return dial(t, temporalClient.ConnectionOptions{}, stop), otelPlugin
}

// NewTestServerWithLogObserver starts RoadRunner with an in-memory slog observer.
func NewTestServerWithLogObserver(t *testing.T, configPath string) *mocklogger.ObservedLogs {
	t.Helper()

	l, oLogger := mocklogger.SlogTestLogger(slog.LevelDebug)
	startContainer(t, configPath, l)
	return oLogger
}

// NewTestServerWithExternalStorage starts RoadRunner with extra plugins and dials with external storage.
func NewTestServerWithExternalStorage(t *testing.T, configPath string, storage converter.ExternalStorage, plugins ...any) *TestServer {
	t.Helper()

	stop := startContainer(t, configPath, append([]any{&logger.Plugin{}}, plugins...)...)
	return dialWithExternalStorage(t, temporalClient.ConnectionOptions{}, storage, stop)
}

// startContainer serves the container and registers an idempotent stop hook on t.Cleanup.
func startContainer(t *testing.T, cfgPath string, plugins ...any) func() {
	t.Helper()

	container, err := InitContainer(cfgPath, plugins...)
	require.NoError(t, err)

	errCh, err := container.Serve()
	require.NoError(t, err)

	stopCh := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		select {
		case er := <-errCh:
			assert.Fail(t, fmt.Sprintf("got error from vertex: %s, error: %v", er.VertexID, er.Error))
		case <-stopCh:
		}
		assert.NoError(t, container.Stop())
	})

	stop := sync.OnceFunc(func() {
		close(stopCh)
		wg.Wait()
	})
	t.Cleanup(stop)

	return stop
}

func dial(t *testing.T, co temporalClient.ConnectionOptions, stop func()) *TestServer {
	t.Helper()

	return dialWithExternalStorage(t, co, converter.ExternalStorage{}, stop)
}

func dialWithExternalStorage(t *testing.T, co temporalClient.ConnectionOptions, storage converter.ExternalStorage, stop func()) *TestServer {
	t.Helper()

	client, err := temporalClient.Dial(temporalClient.Options{
		HostPort:          "127.0.0.1:7233",
		Namespace:         "default",
		DataConverter:     dataconverter.NewDataConverter(converter.GetDefaultDataConverter()),
		Logger:            sdklog.NewStructuredLogger(initLogger()),
		ConnectionOptions: co,
		ExternalStorage:   storage,
	})
	require.NoError(t, err)
	t.Cleanup(client.Close)

	return &TestServer{
		Client: client,
		Stop:   stop,
	}
}

// AssertContainsEvent verifies that workflow history contains at least one event matching match.
func (s *TestServer) AssertContainsEvent(t *testing.T, w temporalClient.WorkflowRun, match func(*history.HistoryEvent) bool) {
	t.Helper()

	i := s.Client.GetWorkflowHistory(
		t.Context(),
		w.GetID(),
		w.GetRunID(),
		false,
		enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT,
	)

	for {
		if !i.HasNext() {
			t.Error("no more events and no match found")
			break
		}

		e, err := i.Next()
		if err != nil {
			t.Error("unable to read history event")
			break
		}

		if match(e) {
			break
		}
	}
}

// AssertNotContainsEvent verifies that workflow history contains no event matching match.
func (s *TestServer) AssertNotContainsEvent(t *testing.T, w temporalClient.WorkflowRun, match func(*history.HistoryEvent) bool) {
	t.Helper()

	i := s.Client.GetWorkflowHistory(
		t.Context(),
		w.GetID(),
		w.GetRunID(),
		false,
		enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT,
	)

	for i.HasNext() {
		e, err := i.Next()
		if err != nil {
			t.Error("unable to read history event")
			break
		}

		if match(e) {
			t.Error("found unexpected event")
			break
		}
	}
}

func initLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelError,
	}))
}

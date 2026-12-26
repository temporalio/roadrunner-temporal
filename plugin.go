package rrtemporal

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/roadrunner-server/endure/v2/dep"
	"github.com/roadrunner-server/errors"
	"github.com/roadrunner-server/events"
	"github.com/roadrunner-server/pool/v2/pool/static_pool"
	"github.com/roadrunner-server/pool/v2/state/process"
	poolworker "github.com/roadrunner-server/pool/v2/worker"
	"github.com/temporalio/roadrunner-temporal/v6/aggregatedpool"
	"github.com/temporalio/roadrunner-temporal/v6/api"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	"github.com/temporalio/roadrunner-temporal/v6/internal/codec/proto"
	tclient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/worker"
)

const (
	// pluginName defines the service name used for configuration lookup and plugin registration.
	pluginName string = "temporal"
	metricsKey string = "temporal.metrics"

	// RrMode env variable key.
	RrMode string = "RR_MODE"
	// RrCodec env variable key.
	RrCodec string = "RR_CODEC"
	// RrCodecVal must stay in sync with the PHP SDK.
	RrCodecVal string = "protobuf"

	// Keep header names aligned with go.temporal.io/sdk/internal/internal_utils.go.
	clientNameHeaderName    = "client-name"
	clientNameHeaderValue   = "temporal-php-2"
	clientVersionHeaderName = "client-version"
	clientBaselineVersion   = "2.5.0"

	defaultResetTimeout = 30 * time.Second
)

type Logger interface {
	NamedLogger(name string) *slog.Logger
}

// temporal holds Temporal client, worker, and plugin extension state.
type temporal struct {
	rrActivityDef atomic.Pointer[aggregatedpool.Activity]
	rrWorkflowDef atomic.Pointer[aggregatedpool.Workflow]
	workflows     map[string]*internal.WorkflowInfo
	activities    map[string]*internal.ActivityInfo
	nexusServices map[string]*internal.NexusServiceInfo
	mh            tclient.MetricsHandler
	tallyCloser   io.Closer
	tlsCfg        *tls.Config
	client        tclient.Client
	workers       []worker.Worker
	workerInfo    []*internal.WorkerInfo

	interceptors   map[string]api.Interceptor
	dataConverters map[string]converter.PayloadConverter
	dataConverter  converter.DataConverter

	storageDrivers  map[string]api.StorageDriver
	externalStorage converter.ExternalStorage
}

type Plugin struct {
	mu sync.RWMutex

	server        api.Server
	log           *slog.Logger
	config        *Config
	statsExporter *StatsExporter
	codec         *proto.Codec
	actP          *static_pool.Pool
	wfP           *static_pool.Pool
	// apiKey is updated from the PHP SDK.
	apiKey atomic.Pointer[string]

	id        string
	wwPID     atomic.Int64
	rrVersion string
	temporal  *temporal

	eventBus events.EventBus
	events   chan events.Event
	stopCh   chan struct{}

	lambdaMode   bool
	lambdaCancel atomic.Pointer[context.CancelFunc]
	lambdaDone   chan struct{}
	// Lock order: invocationMu -> resetMu -> mu.
	invocationMu sync.Mutex
	resetMu      sync.Mutex
	stopped      bool
	inInvocation bool
}

func (p *Plugin) Init(cfg api.Configurer, log Logger, server api.Server) error {
	const op = errors.Op("temporal_plugin_init")

	if !cfg.Has(pluginName) {
		return errors.E(op, errors.Disabled)
	}

	err := cfg.UnmarshalKey(pluginName, &p.config)
	if err != nil {
		return errors.E(op, err)
	}

	// Parse legacy flat metrics keys while keeping prometheus as the default driver.
	if p.config.Metrics != nil {
		switch p.config.Metrics.Driver {
		case driverStatsd:
			err = cfg.UnmarshalKey(metricsKey, &p.config.Metrics.Statsd)
		case "", driverPrometheus:
			err = cfg.UnmarshalKey(metricsKey, &p.config.Metrics.Prometheus)
		}
		if err != nil {
			return errors.E(op, err)
		}
	}

	err = p.config.InitDefault()
	if err != nil {
		return errors.E(op, err)
	}

	p.temporal = &temporal{}
	p.log = log.NamedLogger(pluginName)
	p.server = server
	p.rrVersion = cfg.RRVersion()

	p.events = make(chan events.Event, 1)
	p.eventBus, p.id = events.NewEventBus()
	p.stopCh = make(chan struct{})
	p.statsExporter = newStatsExporter(p)

	if p.config.TLS != nil {
		p.temporal.tlsCfg, err = initTLS(p.config)
		if err != nil {
			return errors.E(op, err)
		}
	}

	if p.config.Metrics != nil {
		p.temporal.mh, p.temporal.tallyCloser, err = initMetrics(p.config, p.log)
		if err != nil {
			return errors.E(op, err)
		}
	}

	// Initialize interceptors, data converters, and storage drivers.
	p.temporal.interceptors = make(map[string]api.Interceptor)
	p.temporal.dataConverters = make(map[string]converter.PayloadConverter)
	p.temporal.storageDrivers = make(map[string]api.StorageDriver)

	return nil
}

func (p *Plugin) Serve() chan error {
	errCh := make(chan error, 1)
	const op = errors.Op("temporal_plugin_serve")

	p.mu.Lock()
	defer p.mu.Unlock()

	err := p.initExternalStorage()
	if err != nil {
		errCh <- errors.E(op, err)
		return errCh
	}

	runtimeAPI := os.Getenv(lambdaRuntimeAPIEnv)
	p.lambdaMode = runtimeAPI != ""

	err = p.eventBus.SubscribeP(p.id, fmt.Sprintf("*.%s", events.EventWorkerStopped.String()), p.events)
	if err != nil {
		errCh <- errors.E(op, err)
		return errCh
	}

	err = p.initPool()
	if err != nil {
		p.eventBus.Unsubscribe(p.id)
		errCh <- errors.E(op, err)
		return errCh
	}

	if p.lambdaMode {
		p.log.Info("lambda runtime detected, cycling workers per invocation")
		lambdaCtx, cancel := context.WithCancel(context.Background())
		p.lambdaCancel.Store(new(cancel))
		lambdaDone := make(chan struct{})
		p.lambdaDone = lambdaDone

		go p.serveLambda(lambdaCtx, runtimeAPI, errCh, lambdaDone)
	}

	stopCh := p.stopCh
	eventsCh := p.events
	go func() {
		for {
			select {
			case ev := <-eventsCh:
				if err := p.handleWorkerStoppedEvent(ev); err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}

			case <-stopCh:
				return
			}
		}
	}()

	return errCh
}

// handleWorkerStoppedEvent handles worker-stop notifications from the pool watcher.
func (p *Plugin) handleWorkerStoppedEvent(ev events.Event) error {
	const op = errors.Op("temporal_plugin_serve")

	// The pool watcher allocates a replacement before emitting EventWorkerStopped.
	// Activity workers are stateless, so only workflow worker exits need a sticky-cache
	// purge or a full pool reset.
	pid := p.wwPID.Load()
	if pid > 0 && ev.Message() == "process exited, pid: "+strconv.FormatInt(pid, 10) {
		if p.lambdaMode {
			return p.handleLambdaWorkflowWorkerStop(ev.Message())
		}

		p.log.Debug("workflow worker stopped, resetting", "message", ev.Message())
		if errR := p.Reset(); errR != nil {
			return errors.E(op, fmt.Errorf("error during reset (event: %s): %w", ev.Message(), errR))
		}

		return nil
	}

	p.log.Debug("activity worker stopped, replaced by the pool", "message", ev.Message())

	return nil
}

// handleLambdaWorkflowWorkerStop updates the tracked workflow worker PID, stops active
// Lambda Temporal workers outside p.mu before purging the sticky cache, and restarts
// them if the invocation is still active.
func (p *Plugin) handleLambdaWorkflowWorkerStop(message string) error {
	p.resetMu.Lock()
	defer p.resetMu.Unlock()

	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return nil
	}

	if p.wfP != nil {
		if wfWorkers := p.wfP.Workers(); len(wfWorkers) > 0 {
			p.wwPID.Store(wfWorkers[0].Pid())
		}
	}

	var workers []worker.Worker
	if p.temporal != nil {
		workers = p.temporal.workers
		p.temporal.workers = nil
	}
	p.mu.Unlock()

	if len(workers) == 0 {
		p.log.Debug("workflow worker stopped between invocations, updated workflow worker pid",
			"message", message,
			"pid", p.wwPID.Load(),
		)
		return nil
	}

	p.log.Debug("workflow worker stopped during invocation, purging sticky cache",
		"message", message,
		"pid", p.wwPID.Load(),
	)
	stopWorkers(workers)
	worker.PurgeStickyWorkflowCache()

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.stopped || !p.inInvocation || len(p.temporal.workerInfo) == 0 || len(p.temporal.workers) > 0 {
		return nil
	}

	return p.startTemporalWorkersLocked(cloneWorkerInfo(p.temporal.workerInfo, p.config.Lambda.GracefulTimeout, p.log))
}

func (p *Plugin) Stop(ctx context.Context) error {
	if cancel := p.lambdaCancel.Load(); cancel != nil {
		(*cancel)()
	}

	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return nil
	}
	p.stopped = true

	if p.eventBus != nil {
		p.eventBus.Unsubscribe(p.id)
		p.eventBus = nil
	}
	if p.stopCh != nil {
		close(p.stopCh)
		p.stopCh = nil
	}

	// Detach owned resources under p.mu so shutdown cleanup never mutates p after timeout
	// and never blocks read-only callers behind worker drain.
	var (
		workers     []worker.Worker
		tallyCloser io.Closer
		tc          tclient.Client
	)
	if p.temporal != nil {
		workers = p.temporal.workers
		p.temporal.workers = nil
		tallyCloser = p.temporal.tallyCloser
		p.temporal.tallyCloser = nil
		tc = p.temporal.client
		p.temporal.client = nil
	}
	wfP := p.wfP
	p.wfP = nil
	actP := p.actP
	p.actP = nil
	lambdaDone := p.lambdaDone
	p.lambdaDone = nil
	log := p.log
	p.mu.Unlock()

	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)

		// Stop polling before destroying pools so retiring workers cannot accept tasks during drain.
		stopWorkers(workers)

		if lambdaDone != nil {
			select {
			case <-lambdaDone:
			case <-ctx.Done():
			}
		}

		// Serialize pool destruction with any in-flight Reset after stopCh cancels it.
		p.resetMu.Lock()
		if wfP != nil {
			wfP.Destroy(ctx)
		}

		if actP != nil {
			actP.Destroy(ctx)
		}
		p.resetMu.Unlock()

		if tallyCloser != nil {
			if err := tallyCloser.Close(); err != nil && log != nil {
				log.Error("failed to close tally metrics", "error", err)
			}
		}

		if tc != nil {
			tc.Close()
		}
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-doneCh:
		return nil
	}
}

func (p *Plugin) Workers() []*process.State {
	p.mu.RLock()
	if p.wfP == nil && p.actP == nil {
		p.mu.RUnlock()
		return nil
	}

	var wfWorkers, actWorkers []*poolworker.Process
	if p.wfP != nil {
		wfWorkers = p.wfP.Workers()
	}
	if p.actP != nil {
		actWorkers = p.actP.Workers()
	}
	log := p.log
	p.mu.RUnlock()

	workers := slices.Concat(wfWorkers, actWorkers)
	states := make([]*process.State, 0, len(workers))

	for _, w := range workers {
		st, err := process.WorkerProcessState(w)
		if err != nil {
			if log != nil {
				log.Error("worker process state error", "error", err)
			}
			continue
		}

		states = append(states, st)
	}

	return states
}

func (p *Plugin) Reset() error {
	const op = errors.Op("temporal_reset")

	p.mu.RLock()
	if p.stopped {
		p.mu.RUnlock()
		return errors.E(op, errors.Str("plugin is stopped"))
	}
	p.mu.RUnlock()

	p.resetMu.Lock()
	defer p.resetMu.Unlock()

	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return errors.E(op, errors.Str("plugin is stopped"))
	}

	if p.wfP == nil || p.actP == nil {
		p.mu.Unlock()
		return errors.E(op, errors.Str("worker pool is not initialized"))
	}

	p.log.Info("reset signal received, resetting activity and workflow worker pools")

	// Detach Temporal workers and snapshot pools under p.mu so read-only callers and Stop do not block.
	var workers []worker.Worker
	if p.temporal != nil {
		workers = p.temporal.workers
		p.temporal.workers = nil
	}
	wfP := p.wfP
	actP := p.actP
	codec := p.codec
	rrVersion := p.rrVersion
	stopCh := p.stopCh
	resetTimeout := defaultResetTimeout
	if p.config != nil && p.config.Activities != nil && p.config.Activities.ResetTimeout > 0 {
		resetTimeout = p.config.Activities.ResetTimeout
	}
	p.mu.Unlock()

	// Stop Temporal workers before purging the sticky workflow cache.
	stopWorkers(workers)
	worker.PurgeStickyWorkflowCache()

	if stopCh != nil {
		select {
		case <-stopCh:
			return errors.E(op, errors.Str("plugin is stopped"))
		default:
		}
	}

	resetCtx, cancelReset := context.WithCancel(context.Background())
	if stopCh != nil {
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			select {
			case <-stopCh:
				cancelReset()
			case <-resetCtx.Done():
			}
		}()
		defer func() {
			cancelReset()
			<-watchDone
		}()
	} else {
		defer cancelReset()
	}

	ctxPool, cancelPool := context.WithTimeout(resetCtx, resetTimeout)
	defer cancelPool()

	var (
		errWp, errAp error
		wg           sync.WaitGroup
	)
	wg.Go(func() {
		errWp = wfP.Reset(ctxPool)
	})
	wg.Go(func() {
		errAp = actP.Reset(ctxPool)
	})
	wg.Wait()

	if resetCtx.Err() != nil {
		return errors.E(op, errors.Str("plugin is stopped"))
	}

	if errWp != nil {
		return errors.E(op, errWp)
	}
	p.log.Info("workflow pool restarted")

	if errAp != nil {
		return errors.E(op, errAp)
	}
	p.log.Info("activity pool restarted")

	wfWorkers := wfP.Workers()
	if len(wfWorkers) < 1 {
		return errors.E(op, errors.Str("failed to allocate a workflow worker"))
	}

	p.wwPID.Store(wfWorkers[0].Pid())

	wi, err := WorkerInfo(codec, wfP, rrVersion, int(p.wwPID.Load()))
	if err != nil {
		return err
	}

	if len(wi) == 0 {
		return errors.E(op, errors.Str("worker info should contain at least 1 worker"))
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.stopped {
		return errors.E(op, errors.Str("plugin is stopped"))
	}

	p.temporal.workerInfo = wi
	p.temporal.activities = ActivitiesInfo(wi)
	p.temporal.workflows = WorkflowsInfo(wi)
	p.temporal.nexusServices = NexusServicesInfo(wi)

	if p.lambdaMode {
		if !p.inInvocation {
			return nil
		}

		return p.startTemporalWorkersLocked(cloneWorkerInfo(wi, p.config.Lambda.GracefulTimeout, p.log))
	}

	return p.startTemporalWorkersLocked(wi)
}

// Collects registers dependency injection collectors for worker interceptors, payload converters, and storage drivers.
func (p *Plugin) Collects() []*dep.In {
	return []*dep.In{
		dep.Fits(func(pp any) {
			mdw := pp.(api.Interceptor)
			p.mu.Lock()
			if _, exists := p.temporal.interceptors[mdw.Name()]; exists {
				p.log.Warn("interceptor with this name is already registered, overwriting",
					"name", mdw.Name(),
				)
			}
			p.temporal.interceptors[mdw.Name()] = mdw
			p.mu.Unlock()
		}, (*api.Interceptor)(nil)),
		dep.Fits(func(pp any) {
			pc := pp.(converter.PayloadConverter)
			p.mu.Lock()
			if _, exists := p.temporal.dataConverters[pc.Encoding()]; exists {
				p.log.Warn("data converter with this encoding is already registered, overwriting",
					"encoding", pc.Encoding(),
				)
			}
			p.temporal.dataConverters[pc.Encoding()] = pc
			p.mu.Unlock()
		}, (*converter.PayloadConverter)(nil)),
		dep.Fits(func(pp any) {
			sd := pp.(api.StorageDriver)
			p.mu.Lock()
			if _, exists := p.temporal.storageDrivers[sd.Name()]; exists {
				p.log.Warn("storage driver with this name is already registered, overwriting",
					"name", sd.Name(),
				)
			}
			p.temporal.storageDrivers[sd.Name()] = sd
			p.mu.Unlock()
		}, (*api.StorageDriver)(nil)),
	}
}

func (p *Plugin) Name() string {
	return pluginName
}

func (p *Plugin) RPC() any {
	return &rpc{plugin: p}
}

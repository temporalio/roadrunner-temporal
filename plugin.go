package rrtemporal

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"log/slog"
	"os"

	"github.com/roadrunner-server/endure/v2/dep"
	"github.com/roadrunner-server/errors"
	"github.com/roadrunner-server/events"
	"github.com/roadrunner-server/pool/v2/state/process"
	"github.com/temporalio/roadrunner-temporal/v6/aggregatedpool"
	"github.com/temporalio/roadrunner-temporal/v6/api"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	"github.com/temporalio/roadrunner-temporal/v6/internal/codec/proto"
	tclient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/worker"

	"github.com/roadrunner-server/pool/v2/pool/static_pool"
)

const (
	// pluginName defines the service name used for configuration lookup and plugin registration.
	pluginName string = "temporal"
	metricsKey string = "temporal.metrics"

	// RrMode env variable key
	RrMode string = "RR_MODE"
	// RrCodec env variable key
	RrCodec string = "RR_CODEC"
	// RrCodecVal - codec name should be in sync with the PHP-SDK
	RrCodecVal string = "protobuf"

	// temporal, sync with https://github.com/temporalio/sdk-go/blob/master/internal/internal_utils.go#L44
	clientNameHeaderName    = "client-name"
	clientNameHeaderValue   = "temporal-php-2"
	clientVersionHeaderName = "client-version"
	clientBaselineVersion   = "2.5.0"
)

type Logger interface {
	NamedLogger(name string) *slog.Logger
}

// temporal structure contains temporal specific structures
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
	// updated from the PHP SDK
	apiKey atomic.Pointer[string]

	id        string
	wwPID     int
	rrVersion string
	temporal  *temporal

	eventBus events.EventBus
	events   chan events.Event
	stopCh   chan struct{}

	lambdaMode   bool
	lambdaCancel atomic.Pointer[context.CancelFunc]
	invocationMu sync.Mutex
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

	/*
		Parse metrics configuration
		default (no BC): prometheus
	*/
	if p.config.Metrics != nil {
		switch p.config.Metrics.Driver {
		case driverStatsd:
			err = cfg.UnmarshalKey(metricsKey, &p.config.Metrics.Statsd)
			if err != nil {
				return errors.E(op, err)
			}
		default:
			err = cfg.UnmarshalKey(metricsKey, &p.config.Metrics.Prometheus)
			if err != nil {
				return errors.E(op, err)
			}
		}
	}

	err = p.config.InitDefault()
	if err != nil {
		return errors.E(op, err)
	}
	// init temporal section
	p.temporal = &temporal{}
	// CONFIG INIT END -----

	p.log = log.NamedLogger(pluginName)

	p.server = server
	p.rrVersion = cfg.RRVersion()

	// events
	p.events = make(chan events.Event, 1)
	p.eventBus, p.id = events.NewEventBus()
	p.stopCh = make(chan struct{}, 1)
	p.statsExporter = newStatsExporter(p)

	// initialize TLS
	if p.config.TLS != nil {
		p.temporal.tlsCfg, err = initTLS(p.config)
		if err != nil {
			return errors.E(op, err)
		}
	}

	// here we need to check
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

	p.lambdaMode = os.Getenv(lambdaRuntimeAPIEnv) != ""

	err = p.initPool()
	if err != nil {
		errCh <- errors.E(op, err)
		return errCh
	}

	err = p.eventBus.SubscribeP(p.id, fmt.Sprintf("*.%s", events.EventWorkerStopped.String()), p.events)
	if err != nil {
		errCh <- errors.E(op, err)
		return errCh
	}

	if p.lambdaMode {
		p.log.Info("lambda runtime detected, cycling workers per invocation")
		lambdaCtx, cancel := context.WithCancel(context.Background())
		p.lambdaCancel.Store(new(cancel))

		go p.serveLambda(lambdaCtx)
	}

	go func() {
		for {
			select {
			case ev := <-p.events:
				// The pool's worker-watcher already re-allocated a replacement for the
				// dead worker before emitting this event. Activity workers are stateless
				// and their tasks are retried by the Temporal server, so the replacement
				// is enough. Only the stateful workflow worker needs a full reset (purge
				// the sticky workflow cache and replay).
				//
				// The watcher message is "process exited, pid: <PID>". A workflow-worker
				// death always contains its PID, so it always matches; the only
				// imperfection is that an activity PID which contains the WF PID as a
				// substring also triggers a full reset - a harmless over-reset, never a
				// missed workflow-worker death.
				switch strings.Contains(ev.Message(), strconv.Itoa(p.wwPID)) {
				// stopped workflow worker -> full reset
				case true:
					if p.lambdaMode {
						p.log.Debug("workflow worker stopped between invocations, purging the sticky cache",
							"message", ev.Message())
						p.mu.Lock()
						p.stopTemporalWorkersLocked()
						p.mu.Unlock()

						continue
					}

					p.log.Debug("workflow worker stopped, resetting", "message", ev.Message())
					errR := p.Reset()
					if errR != nil {
						errCh <- errors.E(op, errors.Errorf("error during reset: %#v, event: %s", errR, ev.Message()))
						return
					}
				// stopped one of the activity workers -> already replaced by the pool, nothing to do
				case false:
					p.log.Debug("activity worker stopped, replaced by the pool", "message", ev.Message())
				}

			case <-p.stopCh:
				return
			}
		}
	}()

	return errCh
}

func (p *Plugin) Stop(ctx context.Context) error {
	if cancel := p.lambdaCancel.Load(); cancel != nil {
		(*cancel)()
	}

	doneCh := make(chan struct{}, 1)

	go func() {
		p.mu.Lock()
		defer p.mu.Unlock()

		p.stopped = true

		// stop events
		p.eventBus.Unsubscribe(p.id)
		p.stopCh <- struct{}{}
		p.eventBus = nil

		// stop receiving tasks: polling must stop before the pools are destroyed,
		// otherwise a retiring worker can accept a queued task while the pools are draining
		p.stopTemporalWorkersLocked()

		// destroy worker pools
		// WP
		if p.wfP != nil {
			p.wfP.Destroy(ctx)
		}

		// ACT pool
		if p.actP != nil {
			p.actP.Destroy(ctx)
		}

		// might be nil if the user didn't set the metrics
		if p.temporal.tallyCloser != nil {
			if err := p.temporal.tallyCloser.Close(); err != nil {
				p.log.Error("failed to close tally metrics", "error", err)
			}
		}

		// in case if the Serve func was interrupted
		if p.temporal.client != nil {
			p.temporal.client.Close()
		}

		doneCh <- struct{}{}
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
	defer p.mu.RUnlock()

	workers := slices.Concat(p.wfP.Workers(), p.actP.Workers())
	states := make([]*process.State, 0, len(workers))

	for _, w := range workers {
		st, err := process.WorkerProcessState(w)
		if err != nil {
			// log the error and continue
			p.log.Error("worker process state error", "error", err)
			continue
		}

		states = append(states, st)
	}

	return states
}

func (p *Plugin) Reset() error {
	const op = errors.Op("temporal_reset")

	p.mu.Lock()
	defer p.mu.Unlock()

	p.log.Info("reset signal received, resetting activity and workflow worker pools")

	// stop temporal workers
	for i := 0; i < len(p.temporal.workers); i++ {
		p.temporal.workers[i].Stop()
	}

	p.temporal.workers = nil
	worker.PurgeStickyWorkflowCache()

	ctxW, cancelW := context.WithTimeout(context.Background(), time.Second*30)
	defer cancelW()
	errWp := p.wfP.Reset(ctxW)
	if errWp != nil {
		return errors.E(op, errWp)
	}

	p.log.Info("workflow pool restarted")

	if len(p.wfP.Workers()) < 1 {
		return errors.E(op, errors.Str("failed to allocate a workflow worker"))
	}

	p.wwPID = int(p.wfP.Workers()[0].Pid())

	ctxA, cancelA := context.WithTimeout(context.Background(), time.Second*30)
	defer cancelA()
	errAp := p.actP.Reset(ctxA)
	if errAp != nil {
		return errors.E(op, errAp)
	}
	p.log.Info("activity pool restarted")

	// get worker info
	wi, err := WorkerInfo(p.codec, p.wfP, p.rrVersion, p.wwPID)
	if err != nil {
		return err
	}

	return p.startWorkers(p.getWfDef(), p.getActDef(), aggregatedpool.NewNexusHandler(p.codec, p.actP, p.log, p.config.Namespace), wi)
}

// startWorkers creates and starts the Temporal workers from the worker info.
// The caller must hold p.mu.
func (p *Plugin) startWorkers(wfDef *aggregatedpool.Workflow, actDef *aggregatedpool.Activity, nexusHandler *aggregatedpool.NexusHandler, wi []*internal.WorkerInfo) error {
	workers, err := aggregatedpool.TemporalWorkers(wfDef, actDef, nexusHandler, wi, p.log, p.temporal.client, p.temporal.interceptors, p.config.Interceptors)
	if err != nil {
		return err
	}

	if err := startWorkerSlice(workers); err != nil {
		return err
	}

	p.temporal.workers = workers
	p.temporal.activities = ActivitiesInfo(wi)
	p.temporal.workflows = WorkflowsInfo(wi)
	p.temporal.nexusServices = NexusServicesInfo(wi)

	return nil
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

package rrtemporal

import (
	"context"
	stderr "errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/cactus/go-statsd-client/v5/statsd"
	prom "github.com/prometheus/client_golang/prometheus"
	"github.com/roadrunner-server/errors"
	"github.com/roadrunner-server/pool/v2/fsm"
	"github.com/temporalio/roadrunner-temporal/v6/api"
	"github.com/uber-go/tally/v4"
	"github.com/uber-go/tally/v4/prometheus"
	tclient "go.temporal.io/sdk/client"
)

const (
	namespace                 = "rr_temporal"
	prometheusShutdownTimeout = 5 * time.Second
)

// MetricsCollector returns the Prometheus collector for RoadRunner worker statistics.
func (p *Plugin) MetricsCollector() []prom.Collector {
	return []prom.Collector{p.statsExporter}
}

func newStatsExporter(stats api.Informer) *StatsExporter {
	return &StatsExporter{
		TotalMemoryDesc:  prom.NewDesc(prom.BuildFQName(namespace, "", "workers_memory_bytes"), "Memory usage by workers", nil, nil),
		StateDesc:        prom.NewDesc(prom.BuildFQName(namespace, "", "worker_state"), "Worker current state", []string{"state", "pid"}, nil),
		WorkerMemoryDesc: prom.NewDesc(prom.BuildFQName(namespace, "", "worker_memory_bytes"), "Worker current memory usage", []string{"pid"}, nil),
		TotalWorkersDesc: prom.NewDesc(prom.BuildFQName(namespace, "", "total_workers"), "Total number of workers used by the plugin", nil, nil),
		WorkersReady:     prom.NewDesc(prom.BuildFQName(namespace, "", "workers_ready"), "Workers currently in ready state", nil, nil),
		WorkersWorking:   prom.NewDesc(prom.BuildFQName(namespace, "", "workers_working"), "Workers currently in working state", nil, nil),
		WorkersInvalid:   prom.NewDesc(prom.BuildFQName(namespace, "", "workers_invalid"), "Workers currently in invalid,killing,destroyed,errored,inactive states", nil, nil),
		Workers:          stats,
	}
}

type prometheusCloser struct {
	scopeCloser io.Closer
	server      *http.Server
}

func (c *prometheusCloser) Close() error {
	scopeErr := c.scopeCloser.Close()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), prometheusShutdownTimeout)
	defer cancel()

	srvErr := c.server.Shutdown(shutdownCtx)
	if srvErr != nil {
		_ = c.server.Close()
	}

	return stderr.Join(scopeErr, srvErr)
}

func newPrometheusScope(c prometheus.Configuration, prefix string, log *slog.Logger) (tally.Scope, io.Closer, error) {
	opts := prometheus.Options{
		Registerer: prom.NewRegistry(),
		OnRegisterError: func(err error) {
			log.Error("prometheus registry", "error", err)
		},
	}

	switch c.TimerType {
	case MetricsTypeSummary:
		opts.DefaultTimerType = prometheus.SummaryTimerType
	case metricsTypeHistogram:
		opts.DefaultTimerType = prometheus.HistogramTimerType
	}

	reporter := prometheus.NewReporter(opts)

	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", c.ListenAddress)
	if err != nil {
		return nil, nil, err
	}

	mux := http.NewServeMux()
	mux.Handle("/metrics", reporter.HTTPHandler())

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: time.Minute,
	}

	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !stderr.Is(serveErr, http.ErrServerClosed) {
			log.Error("prometheus http server", "error", serveErr)
		}
	}()

	// The Prometheus sanitizer replaces '-' and '.' with '_'.
	scopeOpts := tally.ScopeOptions{
		CachedReporter:  reporter,
		Separator:       prometheus.DefaultSeparator,
		SanitizeOptions: &prometheus.DefaultSanitizerOpts,
		Prefix:          prefix,
	}
	scope, scopeCloser := tally.NewRootScope(scopeOpts, time.Second)

	return scope, &prometheusCloser{scopeCloser: scopeCloser, server: srv}, nil
}

func cactusTagFormat(format StatsdTagFormat) (statsd.TagFormat, error) {
	switch format {
	case StatsdTagFormatDefault:
		return 0, nil
	case StatsdTagFormatDatadog:
		return statsd.SuffixOctothorpe, nil
	case StatsdTagFormatInfluxDB:
		return statsd.InfixComma, nil
	case StatsdTagFormatGraphite:
		return statsd.InfixSemicolon, nil
	default:
		return 0, errors.Errorf("unsupported statsd tag format: %q", format)
	}
}

func newStatsdScope(statsdConfig *Statsd, log *slog.Logger) (tally.Scope, io.Closer, error) {
	tagFormat, err := cactusTagFormat(statsdConfig.TagFormat)
	if err != nil {
		return nil, nil, err
	}

	st, err := statsd.NewClientWithConfig(&statsd.ClientConfig{
		Address:       statsdConfig.HostPort,
		UseBuffered:   true,
		FlushInterval: statsdConfig.FlushInterval,
		FlushBytes:    statsdConfig.FlushBytes,
		TagFormat:     tagFormat,
	})
	if err != nil {
		return nil, nil, err
	}

	reporter := newStatsdReporter(st, statsdConfig.TagFormat, statsdConfig.TagSeparator, log)
	scopeOpts := tally.ScopeOptions{
		Tags:           statsdConfig.Tags,
		Prefix:         statsdConfig.Prefix,
		CachedReporter: reporter,
	}

	scope, closer := tally.NewRootScope(scopeOpts, time.Second)

	return scope, closer, nil
}

type tallyMetricsHandler struct {
	scope tally.Scope
}

func (m tallyMetricsHandler) WithTags(tags map[string]string) tclient.MetricsHandler {
	return tallyMetricsHandler{scope: m.scope.Tagged(tags)}
}

func (m tallyMetricsHandler) Counter(name string) tclient.MetricsCounter {
	return m.scope.Counter(name)
}

func (m tallyMetricsHandler) Gauge(name string) tclient.MetricsGauge {
	return m.scope.Gauge(name)
}

func (m tallyMetricsHandler) Timer(name string) tclient.MetricsTimer {
	return m.scope.Timer(name)
}

// initMetrics initializes the configured Temporal SDK metrics handler.
func initMetrics(cfg *Config, log *slog.Logger) (tclient.MetricsHandler, io.Closer, error) {
	switch cfg.Metrics.Driver {
	case driverPrometheus:
		ms, cl, err := newPrometheusScope(prometheus.Configuration{
			ListenAddress: cfg.Metrics.Prometheus.Address,
			TimerType:     cfg.Metrics.Prometheus.Type,
		}, cfg.Metrics.Prometheus.Prefix, log)
		if err != nil {
			return nil, nil, err
		}

		return tallyMetricsHandler{scope: ms}, cl, nil
	case driverStatsd:
		ms, cl, err := newStatsdScope(cfg.Metrics.Statsd, log)
		if err != nil {
			return nil, nil, err
		}
		return tallyMetricsHandler{scope: ms}, cl, nil
	default:
		return nil, nil, errors.Errorf("unknown driver provided: %s", cfg.Metrics.Driver)
	}
}

type StatsExporter struct {
	TotalMemoryDesc  *prom.Desc
	StateDesc        *prom.Desc
	WorkerMemoryDesc *prom.Desc
	TotalWorkersDesc *prom.Desc

	WorkersReady   *prom.Desc
	WorkersWorking *prom.Desc
	WorkersInvalid *prom.Desc

	Workers api.Informer
}

func (s *StatsExporter) Describe(d chan<- *prom.Desc) {
	d <- s.TotalWorkersDesc
	d <- s.TotalMemoryDesc
	d <- s.StateDesc
	d <- s.WorkerMemoryDesc

	d <- s.WorkersReady
	d <- s.WorkersWorking
	d <- s.WorkersInvalid
}

func (s *StatsExporter) Collect(ch chan<- prom.Metric) {
	workerStates := s.Workers.Workers()

	var (
		cum     float64
		ready   float64
		working float64
		invalid float64
	)

	for i := range workerStates {
		cum += float64(workerStates[i].MemoryUsage)

		ch <- prom.MustNewConstMetric(s.StateDesc, prom.GaugeValue, 0, workerStates[i].StatusStr, strconv.Itoa(int(workerStates[i].Pid)))
		ch <- prom.MustNewConstMetric(s.WorkerMemoryDesc, prom.GaugeValue, float64(workerStates[i].MemoryUsage), strconv.Itoa(int(workerStates[i].Pid)))

		switch workerStates[i].Status {
		case fsm.StateReady:
			ready++
		case fsm.StateWorking:
			working++
		default:
			invalid++
		}
	}

	ch <- prom.MustNewConstMetric(s.WorkersReady, prom.GaugeValue, ready)
	ch <- prom.MustNewConstMetric(s.WorkersWorking, prom.GaugeValue, working)
	ch <- prom.MustNewConstMetric(s.WorkersInvalid, prom.GaugeValue, invalid)
	ch <- prom.MustNewConstMetric(s.TotalWorkersDesc, prom.GaugeValue, float64(len(workerStates)))
	ch <- prom.MustNewConstMetric(s.TotalMemoryDesc, prom.GaugeValue, cum)
}

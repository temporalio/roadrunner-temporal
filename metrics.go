package rrtemporal

import (
	"io"
	"strconv"
	"time"

	"log/slog"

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
	namespace = "rr_temporal"
)

func (p *Plugin) MetricsCollector() []prom.Collector {
	// p - implements Exporter interface (workers)
	// other - request duration and count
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

func newPrometheusScope(c prometheus.Configuration, prefix string, log *slog.Logger) (tally.Scope, io.Closer, error) {
	reporter, err := c.NewReporter(
		prometheus.ConfigurationOptions{
			Registry: prom.NewRegistry(),
			OnError: func(err error) {
				log.Error("prometheus registry", "error", err)
			},
		},
	)
	if err != nil {
		return nil, nil, err
	}

	// the Prometheus sanitizer replaces - and . in metric names with _
	scopeOpts := tally.ScopeOptions{
		CachedReporter:  reporter,
		Separator:       prometheus.DefaultSeparator,
		SanitizeOptions: &prometheus.DefaultSanitizerOpts,
		Prefix:          prefix,
	}
	scope, closer := tally.NewRootScope(scopeOpts, time.Second)

	return scope, closer, nil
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
		Tags:     statsdConfig.Tags,
		Prefix:   statsdConfig.Prefix,
		Reporter: reporter,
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

// init RR metrics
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
	// send description
	d <- s.TotalWorkersDesc
	d <- s.TotalMemoryDesc
	d <- s.StateDesc
	d <- s.WorkerMemoryDesc

	d <- s.WorkersReady
	d <- s.WorkersWorking
	d <- s.WorkersInvalid
}

func (s *StatsExporter) Collect(ch chan<- prom.Metric) {
	// get the copy of the processes
	workerStates := s.Workers.Workers()

	// cumulative RSS memory in bytes
	var cum float64

	var ready float64
	var working float64
	var invalid float64

	// collect the memory
	for i := range workerStates {
		cum += float64(workerStates[i].MemoryUsage)

		ch <- prom.MustNewConstMetric(s.StateDesc, prom.GaugeValue, 0, workerStates[i].StatusStr, strconv.Itoa(int(workerStates[i].Pid)))
		ch <- prom.MustNewConstMetric(s.WorkerMemoryDesc, prom.GaugeValue, float64(workerStates[i].MemoryUsage), strconv.Itoa(int(workerStates[i].Pid)))

		// sync with sdk/worker/state.go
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

	// send the values to the prometheus
	ch <- prom.MustNewConstMetric(s.TotalWorkersDesc, prom.GaugeValue, float64(len(workerStates)))
	ch <- prom.MustNewConstMetric(s.TotalMemoryDesc, prom.GaugeValue, cum)
}

package rrtemporal

import (
	"log/slog"
	"math"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/cactus/go-statsd-client/v5/statsd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uber-go/tally/v4"
)

type udpCapture struct {
	pc   net.PacketConn
	done chan []string
}

func startUDPCapture(t *testing.T, wantLines int) *udpCapture {
	t.Helper()

	pc, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	require.NoError(t, err)

	done := make(chan []string, 1)
	go func() {
		defer close(done)

		var lines []string
		buf := make([]byte, 64*1024)
		for {
			n, _, readErr := pc.ReadFrom(buf)
			if n > 0 {
				for line := range strings.SplitSeq(string(buf[:n]), "\n") {
					if line != "" && !strings.HasPrefix(line, "tally.internal.") {
						lines = append(lines, line)
					}
				}
			}
			if len(lines) >= wantLines || readErr != nil {
				done <- lines
				return
			}
		}
	}()

	t.Cleanup(func() {
		_ = pc.Close()
	})

	return &udpCapture{pc: pc, done: done}
}

func (c *udpCapture) wait(t *testing.T) []string {
	t.Helper()

	require.NoError(t, c.pc.SetReadDeadline(time.Now().Add(2*time.Second)))
	lines := <-c.done
	_ = c.pc.Close()

	return lines
}

func TestConfig_StatsdInitDefault(t *testing.T) {
	cases := []struct {
		name         string
		metrics      *Metrics
		errContains  string
		wantHostPort string
		wantFlush    int
		wantFormat   StatsdTagFormat
	}{
		{
			name: "nil_statsd_uses_defaults",
			metrics: &Metrics{
				Driver: driverStatsd,
			},
			wantHostPort: "127.0.0.1:8125",
			wantFlush:    1432,
			wantFormat:   StatsdTagFormatDefault,
		},
		{
			name: "valid_datadog",
			metrics: &Metrics{
				Driver: driverStatsd,
				Statsd: &Statsd{
					HostPort:   "127.0.0.1:9125",
					FlushBytes: 512,
					TagFormat:  StatsdTagFormatDatadog,
				},
			},
			wantHostPort: "127.0.0.1:9125",
			wantFlush:    512,
			wantFormat:   StatsdTagFormatDatadog,
		},
		{
			name: "valid_influxdb",
			metrics: &Metrics{
				Driver: driverStatsd,
				Statsd: &Statsd{
					TagFormat: StatsdTagFormatInfluxDB,
				},
			},
			wantHostPort: "127.0.0.1:8125",
			wantFlush:    1432,
			wantFormat:   StatsdTagFormatInfluxDB,
		},
		{
			name: "valid_graphite",
			metrics: &Metrics{
				Driver: driverStatsd,
				Statsd: &Statsd{
					TagFormat: StatsdTagFormatGraphite,
				},
			},
			wantHostPort: "127.0.0.1:8125",
			wantFlush:    1432,
			wantFormat:   StatsdTagFormatGraphite,
		},
		{
			name: "valid_legacy_tag_separator",
			metrics: &Metrics{
				Driver: driverStatsd,
				Statsd: &Statsd{
					TagFormat:    StatsdTagFormatDefault,
					TagSeparator: ",",
				},
			},
			wantHostPort: "127.0.0.1:8125",
			wantFlush:    1432,
			wantFormat:   StatsdTagFormatDefault,
		},
		{
			name: "invalid_tag_format",
			metrics: &Metrics{
				Driver: driverStatsd,
				Statsd: &Statsd{
					TagFormat: StatsdTagFormat("prometheus"),
				},
			},
			errContains: "unsupported temporal.metrics.statsd.tag_format",
		},
		{
			name: "tag_format_and_tag_separator_conflict",
			metrics: &Metrics{
				Driver: driverStatsd,
				Statsd: &Statsd{
					TagFormat:    StatsdTagFormatDatadog,
					TagSeparator: ",",
				},
			},
			errContains: "cannot be set together",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Metrics: tc.metrics}

			err := cfg.InitDefault()
			if tc.errContains != "" {
				require.Error(t, err)
				require.ErrorContains(t, err, tc.errContains)
				return
			}

			require.NoError(t, err)
			require.NotNil(t, cfg.Metrics.Statsd)
			assert.Equal(t, tc.wantHostPort, cfg.Metrics.Statsd.HostPort)
			assert.Equal(t, tc.wantFlush, cfg.Metrics.Statsd.FlushBytes)
			assert.Equal(t, tc.wantFormat, cfg.Metrics.Statsd.TagFormat)
		})
	}
}

func TestStatsdScope_WireFormat(t *testing.T) {
	cases := []struct {
		name         string
		prefix       string
		tagFormat    StatsdTagFormat
		tagSeparator string
		scopeTags    map[string]string
		metricTags   map[string]string
		wantTagging  bool
		wantLines    []string
	}{
		{
			name:       "default_embedded_single_prefix_sorted_tags",
			prefix:     "myapp",
			tagFormat:  StatsdTagFormatDefault,
			scopeTags:  map[string]string{"env": "prod"},
			metricTags: map[string]string{"z": "9", "a": "1"},
			wantLines: []string{
				"myapp.my_counter.a.1.env.prod.z.9:3|c",
				"myapp.my_gauge.a.1.env.prod.z.9:42|g",
				"myapp.my_timer.a.1.env.prod.z.9:25|ms",
			},
		},
		{
			name:         "legacy_tag_separator_sorted",
			prefix:       "myapp",
			tagFormat:    StatsdTagFormatDefault,
			tagSeparator: ",",
			metricTags:   map[string]string{"z": "9", "a": "1"},
			wantLines: []string{
				"myapp.my_counter,a=1,z=9:3|c",
				"myapp.my_gauge,a=1,z=9:42|g",
				"myapp.my_timer,a=1,z=9:25|ms",
			},
		},
		{
			name:        "datadog_suffix_octothorpe",
			prefix:      "myapp",
			tagFormat:   StatsdTagFormatDatadog,
			scopeTags:   map[string]string{"env": "prod"},
			metricTags:  map[string]string{"z": "9", "a": "1"},
			wantTagging: true,
			wantLines: []string{
				"myapp.my_counter:3|c|#a:1,env:prod,z:9",
				"myapp.my_gauge:42|g|#a:1,env:prod,z:9",
				"myapp.my_timer:25|ms|#a:1,env:prod,z:9",
			},
		},
		{
			name:        "influxdb_infix_comma",
			prefix:      "myapp",
			tagFormat:   StatsdTagFormatInfluxDB,
			metricTags:  map[string]string{"z": "9", "a": "1"},
			wantTagging: true,
			wantLines: []string{
				"myapp.my_counter,a=1,z=9:3|c",
				"myapp.my_gauge,a=1,z=9:42|g",
				"myapp.my_timer,a=1,z=9:25|ms",
			},
		},
		{
			name:        "graphite_infix_semicolon",
			prefix:      "myapp",
			tagFormat:   StatsdTagFormatGraphite,
			metricTags:  map[string]string{"z": "9", "a": "1"},
			wantTagging: true,
			wantLines: []string{
				"myapp.my_counter;a=1;z=9:3|c",
				"myapp.my_gauge;a=1;z=9:42|g",
				"myapp.my_timer;a=1;z=9:25|ms",
			},
		},
		{
			name:        "empty_prefix_and_no_tags",
			prefix:      "",
			tagFormat:   StatsdTagFormatDatadog,
			wantTagging: true,
			wantLines: []string{
				"my_counter:3|c",
				"my_gauge:42|g",
				"my_timer:25|ms",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capUDP := startUDPCapture(t, len(tc.wantLines))
			log := slog.New(slog.DiscardHandler)

			scope, closer, err := newStatsdScope(&Statsd{
				HostPort:      capUDP.pc.LocalAddr().String(),
				Prefix:        tc.prefix,
				FlushInterval: time.Hour,
				FlushBytes:    1432,
				Tags:          tc.scopeTags,
				TagFormat:     tc.tagFormat,
				TagSeparator:  tc.tagSeparator,
			}, log)
			require.NoError(t, err)

			assert.True(t, scope.Capabilities().Reporting())
			assert.Equal(t, tc.wantTagging, scope.Capabilities().Tagging())

			tagged := scope
			if len(tc.metricTags) > 0 {
				tagged = scope.Tagged(tc.metricTags)
			}
			tagged.Counter("my_counter").Inc(3)
			tagged.Gauge("my_gauge").Update(42)
			tagged.Timer("my_timer").Record(25 * time.Millisecond)

			require.NoError(t, closer.Close())

			got := capUDP.wait(t)
			require.ElementsMatch(t, tc.wantLines, got)
		})
	}
}

func TestStatsdReporter_Histograms(t *testing.T) {
	cases := []struct {
		name      string
		tagFormat StatsdTagFormat
		tags      map[string]string
		wantLines []string
	}{
		{
			name:      "legacy_embedded_buckets",
			tagFormat: StatsdTagFormatDefault,
			tags:      map[string]string{"env": "prod"},
			wantLines: []string{
				"val_hist.-infinity-0.000000.env.prod:2|c",
				"val_hist.0.000000-10.000000.env.prod:1|c",
				"val_hist.10.000000-infinity.env.prod:3|c",
				"dur_hist.-infinity-0s.env.prod:2|c",
				"dur_hist.0s-100ms.env.prod:1|c",
				"dur_hist.100ms-infinity.env.prod:3|c",
			},
		},
		{
			name:      "datadog_tagged_buckets",
			tagFormat: StatsdTagFormatDatadog,
			tags:      map[string]string{"env": "prod"},
			wantLines: []string{
				"val_hist.-infinity-0.000000:2|c|#env:prod",
				"val_hist.0.000000-10.000000:1|c|#env:prod",
				"val_hist.10.000000-infinity:3|c|#env:prod",
				"dur_hist.-infinity-0s:2|c|#env:prod",
				"dur_hist.0s-100ms:1|c|#env:prod",
				"dur_hist.100ms-infinity:3|c|#env:prod",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capUDP := startUDPCapture(t, len(tc.wantLines))

			fmtVal, err := cactusTagFormat(tc.tagFormat)
			require.NoError(t, err)

			st, err := statsd.NewClientWithConfig(&statsd.ClientConfig{
				Address:       capUDP.pc.LocalAddr().String(),
				UseBuffered:   true,
				FlushInterval: time.Hour,
				FlushBytes:    1432,
				TagFormat:     fmtVal,
			})
			require.NoError(t, err)

			rep := newStatsdReporter(st, tc.tagFormat, "", slog.New(slog.DiscardHandler))

			rep.ReportHistogramValueSamples("val_hist", tc.tags, tally.ValueBuckets{0, 10}, -math.MaxFloat64, 0, 2)
			rep.ReportHistogramValueSamples("val_hist", tc.tags, tally.ValueBuckets{0, 10}, 0, 10, 1)
			rep.ReportHistogramValueSamples("val_hist", tc.tags, tally.ValueBuckets{0, 10}, 10, math.MaxFloat64, 3)

			rep.ReportHistogramDurationSamples("dur_hist", tc.tags, tally.DurationBuckets{0, 100 * time.Millisecond}, time.Duration(math.MinInt64), 0, 2)
			rep.ReportHistogramDurationSamples("dur_hist", tc.tags, tally.DurationBuckets{0, 100 * time.Millisecond}, 0, 100*time.Millisecond, 1)
			rep.ReportHistogramDurationSamples("dur_hist", tc.tags, tally.DurationBuckets{0, 100 * time.Millisecond}, 100*time.Millisecond, time.Duration(math.MaxInt64), 3)

			require.NoError(t, rep.Close())

			got := capUDP.wait(t)
			require.ElementsMatch(t, tc.wantLines, got)
		})
	}
}

func TestInitMetrics_StatsdHandler(t *testing.T) {
	capUDP := startUDPCapture(t, 3)

	cfg := &Config{
		Metrics: &Metrics{
			Driver: driverStatsd,
			Statsd: &Statsd{
				HostPort:      capUDP.pc.LocalAddr().String(),
				Prefix:        "temporal",
				FlushInterval: time.Hour,
				FlushBytes:    1432,
				Tags:          map[string]string{"env": "test"},
				TagFormat:     StatsdTagFormatDatadog,
			},
		},
	}
	require.NoError(t, cfg.InitDefault())

	mh, closer, err := initMetrics(cfg, slog.New(slog.DiscardHandler))
	require.NoError(t, err)

	tagged := mh.WithTags(map[string]string{"queue": "default"})
	tagged.Counter("tasks").Inc(2)
	tagged.Gauge("workers").Update(7)
	tagged.Timer("latency").Record(15 * time.Millisecond)

	require.NoError(t, closer.Close())

	want := []string{
		"temporal.tasks:2|c|#env:test,queue:default",
		"temporal.workers:7|g|#env:test,queue:default",
		"temporal.latency:15|ms|#env:test,queue:default",
	}
	require.ElementsMatch(t, want, capUDP.wait(t))
}

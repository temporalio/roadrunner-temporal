package rrtemporal

import (
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/cactus/go-statsd-client/v5/statsd"
	"github.com/uber-go/tally/v4"
)

const statsdSampleRate float32 = 1.0

var _ tally.CachedStatsReporter = (*statsdReporter)(nil)

type statsdReporter struct {
	statter      statsd.Statter
	log          *slog.Logger
	tagFormat    StatsdTagFormat
	tagSeparator string
}

type statsdCachedMetric struct {
	reporter *statsdReporter
	metric   string
	tags     []statsd.Tag
}

type statsdCachedHistogram struct {
	reporter *statsdReporter
	name     string
	tags     map[string]string
	stTags   []statsd.Tag
}

func newStatsdReporter(statter statsd.Statter, tagFormat StatsdTagFormat, tagSeparator string, log *slog.Logger) *statsdReporter {
	return &statsdReporter{
		statter:      statter,
		log:          log,
		tagFormat:    tagFormat,
		tagSeparator: tagSeparator,
	}
}

func (r *statsdReporter) AllocateCounter(name string, tags map[string]string) tally.CachedCount {
	return r.allocateMetric(name, tags)
}

func (r *statsdReporter) AllocateGauge(name string, tags map[string]string) tally.CachedGauge {
	return r.allocateMetric(name, tags)
}

func (r *statsdReporter) AllocateTimer(name string, tags map[string]string) tally.CachedTimer {
	return r.allocateMetric(name, tags)
}

func (r *statsdReporter) AllocateHistogram(name string, tags map[string]string, _ tally.Buckets) tally.CachedHistogram {
	h := &statsdCachedHistogram{
		reporter: r,
		name:     name,
		tags:     tags,
	}
	if r.tagFormat != StatsdTagFormatDefault {
		h.stTags = sortedStatsdTags(tags)
	}
	return h
}

func (r *statsdReporter) Capabilities() tally.Capabilities {
	return r
}

func (r *statsdReporter) Reporting() bool {
	return true
}

func (r *statsdReporter) Tagging() bool {
	return r.tagFormat != StatsdTagFormatDefault
}

func (r *statsdReporter) Flush() {}

func (r *statsdReporter) Close() error {
	return r.statter.Close()
}

func (r *statsdReporter) allocateMetric(name string, tags map[string]string) *statsdCachedMetric {
	metric, stTags := r.prepareMetric(name, tags)
	return &statsdCachedMetric{
		reporter: r,
		metric:   metric,
		tags:     stTags,
	}
}

func (m *statsdCachedMetric) ReportCount(value int64) {
	m.reporter.logReportErr(m.metric, m.reporter.statter.Inc(m.metric, value, statsdSampleRate, m.tags...))
}

func (m *statsdCachedMetric) ReportGauge(value float64) {
	m.reporter.logReportErr(m.metric, m.reporter.statter.Gauge(m.metric, int64(value), statsdSampleRate, m.tags...))
}

func (m *statsdCachedMetric) ReportTimer(interval time.Duration) {
	m.reporter.logReportErr(m.metric, m.reporter.statter.TimingDuration(m.metric, interval, statsdSampleRate, m.tags...))
}

func (m *statsdCachedMetric) ReportSamples(value int64) {
	m.ReportCount(value)
}

func (h *statsdCachedHistogram) ValueBucket(bucketLowerBound, bucketUpperBound float64) tally.CachedHistogramBucket {
	metric := fmt.Sprintf("%s.%s-%s", h.name, formatValueBound(bucketLowerBound), formatValueBound(bucketUpperBound))
	return h.bucket(metric)
}

func (h *statsdCachedHistogram) DurationBucket(bucketLowerBound, bucketUpperBound time.Duration) tally.CachedHistogramBucket {
	metric := fmt.Sprintf("%s.%s-%s", h.name, formatDurationBound(bucketLowerBound), formatDurationBound(bucketUpperBound))
	return h.bucket(metric)
}

func (h *statsdCachedHistogram) bucket(metric string) tally.CachedHistogramBucket {
	if h.reporter.tagFormat == StatsdTagFormatDefault {
		return &statsdCachedMetric{
			reporter: h.reporter,
			metric:   formatLegacyStatsdName(metric, h.reporter.tagSeparator, h.tags),
		}
	}

	return &statsdCachedMetric{
		reporter: h.reporter,
		metric:   metric,
		tags:     h.stTags,
	}
}

func (r *statsdReporter) prepareMetric(name string, tags map[string]string) (string, []statsd.Tag) {
	if r.tagFormat == StatsdTagFormatDefault {
		return formatLegacyStatsdName(name, r.tagSeparator, tags), nil
	}

	return name, sortedStatsdTags(tags)
}

func (r *statsdReporter) logReportErr(metric string, err error) {
	if err != nil && r.log != nil {
		r.log.Debug("failed to report statsd metric", "metric", metric, "error", err)
	}
}

func formatLegacyStatsdName(name, separator string, tags map[string]string) string {
	if len(tags) == 0 {
		return name
	}

	sepLen := len(separator)
	if sepLen == 0 {
		sepLen = 1
	}

	size := len(name)
	for k, v := range tags {
		size += sepLen + len(k) + 1 + len(v)
	}

	var buf strings.Builder
	buf.Grow(size)
	buf.WriteString(name)
	for _, k := range slices.Sorted(maps.Keys(tags)) {
		if separator == "" {
			buf.WriteByte('.')
			buf.WriteString(k)
			buf.WriteByte('.')
			buf.WriteString(tags[k])
			continue
		}

		buf.WriteString(separator)
		buf.WriteString(k)
		buf.WriteByte('=')
		buf.WriteString(tags[k])
	}

	return buf.String()
}

func sortedStatsdTags(tags map[string]string) []statsd.Tag {
	if len(tags) == 0 {
		return nil
	}

	out := make([]statsd.Tag, 0, len(tags))
	for _, k := range slices.Sorted(maps.Keys(tags)) {
		out = append(out, statsd.Tag{k, tags[k]})
	}

	return out
}

func formatValueBound(bound float64) string {
	if bound == math.MaxFloat64 {
		return "infinity"
	}
	if bound == -math.MaxFloat64 {
		return "-infinity"
	}

	return fmt.Sprintf("%.6f", bound)
}

func formatDurationBound(bound time.Duration) string {
	if bound == time.Duration(math.MaxInt64) {
		return "infinity"
	}
	if bound == time.Duration(math.MinInt64) {
		return "-infinity"
	}

	return bound.String()
}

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

type statsdReporter struct {
	statter      statsd.Statter
	log          *slog.Logger
	tagFormat    StatsdTagFormat
	tagSeparator string
}

func newStatsdReporter(statter statsd.Statter, tagFormat StatsdTagFormat, tagSeparator string, log *slog.Logger) *statsdReporter {
	return &statsdReporter{
		statter:      statter,
		log:          log,
		tagFormat:    tagFormat,
		tagSeparator: tagSeparator,
	}
}

func (r *statsdReporter) ReportCounter(name string, tags map[string]string, value int64) {
	r.reportCount(name, tags, value)
}

func (r *statsdReporter) ReportGauge(name string, tags map[string]string, value float64) {
	metric, stTags := r.prepareMetric(name, tags)
	r.logReportErr(metric, r.statter.Gauge(metric, int64(value), statsdSampleRate, stTags...))
}

func (r *statsdReporter) ReportTimer(name string, tags map[string]string, interval time.Duration) {
	metric, stTags := r.prepareMetric(name, tags)
	r.logReportErr(metric, r.statter.TimingDuration(metric, interval, statsdSampleRate, stTags...))
}

func (r *statsdReporter) ReportHistogramValueSamples(
	name string,
	tags map[string]string,
	_ tally.Buckets,
	bucketLowerBound,
	bucketUpperBound float64,
	samples int64,
) {
	metric := fmt.Sprintf("%s.%s-%s", name, formatValueBound(bucketLowerBound), formatValueBound(bucketUpperBound))
	r.reportCount(metric, tags, samples)
}

func (r *statsdReporter) ReportHistogramDurationSamples(
	name string,
	tags map[string]string,
	_ tally.Buckets,
	bucketLowerBound,
	bucketUpperBound time.Duration,
	samples int64,
) {
	metric := fmt.Sprintf("%s.%s-%s", name, formatDurationBound(bucketLowerBound), formatDurationBound(bucketUpperBound))
	r.reportCount(metric, tags, samples)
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

func (r *statsdReporter) reportCount(name string, tags map[string]string, value int64) {
	metric, stTags := r.prepareMetric(name, tags)
	r.logReportErr(metric, r.statter.Inc(metric, value, statsdSampleRate, stTags...))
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

	var buf strings.Builder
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

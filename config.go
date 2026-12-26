package rrtemporal

import (
	"cmp"
	stderr "errors"
	"io/fs"
	"net/url"
	"os"
	"time"

	"github.com/roadrunner-server/errors"
	"github.com/roadrunner-server/pool/v2/pool"
	tclient "go.temporal.io/sdk/client"
)

// Config holds the configuration for the Temporal client and worker pools.
type Config struct {
	Metrics                *Metrics     `mapstructure:"metrics"`
	Activities             *pool.Config `mapstructure:"activities"`
	TLS                    *TLS         `mapstructure:"tls,omitempty"`
	Interceptors           []string     `mapstructure:"interceptors"`
	DataConverters         []string     `mapstructure:"data_converters"`
	DisableActivityWorkers bool         `mapstructure:"disable_activity_workers"`
	Lambda                 Lambda       `mapstructure:"lambda"`

	Address   string `mapstructure:"address"`
	Namespace string `mapstructure:"namespace"`
	CacheSize int    `mapstructure:"cache_size"`

	// Zero uses the sdk-go default of 60s. Non-zero values outside 1s to 60s are clamped in initTemporalClient.
	WorkerHeartbeatInterval time.Duration `mapstructure:"worker_heartbeat_interval"`

	ExternalStorage *ExternalStorage `mapstructure:"external_storage"`
}

const (
	MetricsTypeSummary   string = "summary"
	metricsTypeHistogram string = "histogram"

	driverPrometheus string = "prometheus"
	driverStatsd     string = "statsd"
)

type ClientAuthType string

const (
	NoClientCert               ClientAuthType = "no_client_cert"
	RequestClientCert          ClientAuthType = "request_client_cert"
	RequireAnyClientCert       ClientAuthType = "require_any_client_cert"
	VerifyClientCertIfGiven    ClientAuthType = "verify_client_cert_if_given"
	RequireAndVerifyClientCert ClientAuthType = "require_and_verify_client_cert"
)

// StatsdTagFormat selects the wire format used to encode StatsD metric tags.
type StatsdTagFormat string

const (
	// StatsdTagFormatDefault preserves legacy behavior by embedding tags in the metric name.
	StatsdTagFormatDefault StatsdTagFormat = ""
	// StatsdTagFormatDatadog encodes tags using DogStatsD suffix syntax (|#key:value).
	StatsdTagFormatDatadog StatsdTagFormat = "datadog"
	// StatsdTagFormatInfluxDB encodes tags using InfluxDB infix syntax (,key=value).
	StatsdTagFormatInfluxDB StatsdTagFormat = "influxdb"
	// StatsdTagFormatGraphite encodes tags using Graphite 1.1+ infix syntax (;key=value).
	StatsdTagFormatGraphite StatsdTagFormat = "graphite"
)

type Statsd struct {
	// HostPort sets the host and port of the StatsD server.
	HostPort string `mapstructure:"host_port"`
	// Prefix sets the metric prefix for StatsD reports.
	Prefix string `mapstructure:"prefix"`
	// FlushInterval sets the maximum interval between packets.
	// If omitted or zero, the StatsD client defaults to 300ms.
	FlushInterval time.Duration `mapstructure:"flush_interval"`
	// FlushBytes sets the maximum UDP packet size in bytes.
	// If omitted or zero, it defaults to 1432 bytes.
	FlushBytes int `mapstructure:"flush_bytes"`
	// Tags sets static tags on the Tally scope.
	Tags map[string]string `mapstructure:"tags"`
	// TagPrefix is kept for v6 configuration compatibility.
	TagPrefix string `mapstructure:"tag_prefix"`
	// TagSeparator sets the separator used to append tags to the metric name when TagFormat is empty.
	TagSeparator string `mapstructure:"tag_separator"`
	// TagFormat selects the tag wire format: datadog, influxdb, or graphite.
	TagFormat StatsdTagFormat `mapstructure:"tag_format"`
}

type Prometheus struct {
	Address string `mapstructure:"address"`
	Type    string `mapstructure:"type"`
	Prefix  string `mapstructure:"prefix"`
}

type Metrics struct {
	Driver     string      `mapstructure:"driver"`
	Prometheus *Prometheus `mapstructure:"prometheus"`
	Statsd     *Statsd     `mapstructure:"statsd"`
}

type TLS struct {
	Key        string         `mapstructure:"key"`
	Cert       string         `mapstructure:"cert"`
	RootCA     string         `mapstructure:"root_ca"`
	AuthType   ClientAuthType `mapstructure:"client_auth_type"`
	ServerName string         `mapstructure:"server_name"`
	UseH2C     bool           `mapstructure:"use_h2c"`
}

type Lambda struct {
	ShutdownBuffer  time.Duration `mapstructure:"shutdown_buffer"`
	GracefulTimeout time.Duration `mapstructure:"graceful_timeout"`
}

const (
	defaultLambdaGracefulTimeout = 5 * time.Second
	lambdaResponseReserve        = time.Second
)

func (l *Lambda) InitDefaults() error {
	const op = errors.Op("init_defaults_temporal_lambda")

	if l.GracefulTimeout < 0 {
		return errors.E(op, errors.Str("temporal.lambda.graceful_timeout must not be negative"))
	}

	if l.ShutdownBuffer < 0 {
		return errors.E(op, errors.Str("temporal.lambda.shutdown_buffer must not be negative"))
	}

	l.GracefulTimeout = cmp.Or(l.GracefulTimeout, defaultLambdaGracefulTimeout)
	l.ShutdownBuffer = cmp.Or(l.ShutdownBuffer, l.GracefulTimeout+lambdaResponseReserve)

	if l.ShutdownBuffer <= l.GracefulTimeout {
		return errors.E(op, errors.Errorf(
			"temporal.lambda.shutdown_buffer (%s) must exceed temporal.lambda.graceful_timeout (%s) to leave room for the Runtime API response",
			l.ShutdownBuffer, l.GracefulTimeout,
		))
	}

	return nil
}

func (c *Config) InitDefault() error {
	const op = errors.Op("init_defaults_temporal")

	if c.Activities == nil {
		c.Activities = &pool.Config{}
	}

	c.Activities.InitDefaults()

	if c.CacheSize < 0 {
		return errors.E(op, errors.Str("temporal.cache_size must not be negative"))
	}

	c.Address = cmp.Or(c.Address, tclient.DefaultHostPort)
	c.CacheSize = cmp.Or(c.CacheSize, 10000)
	c.Namespace = cmp.Or(c.Namespace, "default")

	if c.Metrics != nil {
		c.Metrics.Driver = cmp.Or(c.Metrics.Driver, driverPrometheus)

		switch c.Metrics.Driver {
		case driverPrometheus:
			if c.Metrics.Prometheus == nil {
				c.Metrics.Prometheus = &Prometheus{}
			}

			c.Metrics.Prometheus.Type = cmp.Or(c.Metrics.Prometheus.Type, MetricsTypeSummary)
			switch c.Metrics.Prometheus.Type {
			case MetricsTypeSummary, metricsTypeHistogram:
			default:
				return errors.E(op, errors.Errorf(
					"unsupported temporal.metrics.prometheus.type %q: expected summary or histogram",
					c.Metrics.Prometheus.Type,
				))
			}

			c.Metrics.Prometheus.Address = cmp.Or(c.Metrics.Prometheus.Address, "127.0.0.1:9091")

		case driverStatsd:
			if c.Metrics.Statsd == nil {
				c.Metrics.Statsd = &Statsd{}
			}
			if c.Metrics.Statsd.FlushInterval < 0 {
				return errors.E(op, errors.Str("temporal.metrics.statsd.flush_interval must not be negative"))
			}
			if c.Metrics.Statsd.FlushBytes < 0 {
				return errors.E(op, errors.Str("temporal.metrics.statsd.flush_bytes must not be negative"))
			}
			c.Metrics.Statsd.HostPort = cmp.Or(c.Metrics.Statsd.HostPort, "127.0.0.1:8125")
			c.Metrics.Statsd.FlushBytes = cmp.Or(c.Metrics.Statsd.FlushBytes, 1432)
			switch c.Metrics.Statsd.TagFormat {
			case StatsdTagFormatDefault, StatsdTagFormatDatadog, StatsdTagFormatInfluxDB, StatsdTagFormatGraphite:
			default:
				return errors.E(op, errors.Errorf(
					"unsupported temporal.metrics.statsd.tag_format %q: expected datadog, influxdb, or graphite",
					c.Metrics.Statsd.TagFormat,
				))
			}
			if c.Metrics.Statsd.TagFormat != StatsdTagFormatDefault && c.Metrics.Statsd.TagSeparator != "" {
				return errors.E(op, errors.Str("temporal.metrics.statsd.tag_format and temporal.metrics.statsd.tag_separator cannot be set together"))
			}

		default:
			return errors.E(op, errors.Errorf(
				"unsupported temporal.metrics.driver %q: expected prometheus or statsd",
				c.Metrics.Driver,
			))
		}
	}

	if c.TLS != nil {
		if (c.TLS.Key == "") != (c.TLS.Cert == "") {
			return errors.E(op, errors.Str("temporal.tls.key and temporal.tls.cert must be set together"))
		}

		if c.TLS.Key != "" {
			if _, err := os.Stat(c.TLS.Key); err != nil {
				if stderr.Is(err, fs.ErrNotExist) {
					return errors.E(op, errors.Errorf("private key file '%s' does not exist", c.TLS.Key))
				}

				return errors.E(op, err)
			}
		}

		if c.TLS.Cert != "" {
			if _, err := os.Stat(c.TLS.Cert); err != nil {
				if stderr.Is(err, fs.ErrNotExist) {
					return errors.E(op, errors.Errorf("public certificate file '%s' does not exist", c.TLS.Cert))
				}

				return errors.E(op, err)
			}
		}

		if c.TLS.RootCA != "" {
			if _, err := os.Stat(c.TLS.RootCA); err != nil {
				if stderr.Is(err, fs.ErrNotExist) {
					return errors.E(op, errors.Errorf("root CA file '%s' does not exist", c.TLS.RootCA))
				}
				return errors.E(op, err)
			}
		}
	}

	if c.ExternalStorage != nil {
		c.ExternalStorage.Driver = cmp.Or(c.ExternalStorage.Driver, externalStorageDriverS3)

		if c.ExternalStorage.PayloadSizeThreshold < 0 {
			return errors.E(op, errors.Str("external_storage.payload_size_threshold must not be negative"))
		}

		s3cfg := c.ExternalStorage.S3
		switch c.ExternalStorage.Driver {
		case externalStorageDriverS3:
			if s3cfg == nil || s3cfg.Bucket == "" {
				return errors.E(op, errors.Str("external_storage.s3.bucket must be set for the s3 driver"))
			}

			if s3cfg.Endpoint != "" {
				u, err := url.Parse(s3cfg.Endpoint)
				if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
					return errors.E(op, errors.Errorf("external_storage.s3.endpoint must be an absolute http or https URL, got %q", s3cfg.Endpoint))
				}
			}

			if (s3cfg.Key == "") != (s3cfg.Secret == "") {
				return errors.E(op, errors.Str("external_storage.s3.key and external_storage.s3.secret must be set together"))
			}
		default:
			if s3cfg != nil {
				return errors.E(op, errors.Errorf("external_storage.s3 is set, but the driver is %q", c.ExternalStorage.Driver))
			}
		}
	}

	// Validate interceptor names.
	if len(c.Interceptors) > 0 {
		seen := make(map[string]struct{}, len(c.Interceptors))
		for _, name := range c.Interceptors {
			if name == "" {
				return errors.E(op, errors.Str("interceptor name must not be empty"))
			}
			if _, exists := seen[name]; exists {
				return errors.E(op, errors.Errorf("duplicate interceptor name %q", name))
			}
			seen[name] = struct{}{}
		}
	}

	// Validate data converter encodings.
	if len(c.DataConverters) > 0 {
		seen := make(map[string]struct{}, len(c.DataConverters))
		for _, encoding := range c.DataConverters {
			if encoding == "" {
				return errors.E(op, errors.Str("data converter encoding must not be empty"))
			}
			if _, exists := seen[encoding]; exists {
				return errors.E(op, errors.Errorf("duplicate data converter encoding %q", encoding))
			}
			seen[encoding] = struct{}{}
		}
	}

	if err := c.Lambda.InitDefaults(); err != nil {
		return errors.E(op, err)
	}

	return nil
}

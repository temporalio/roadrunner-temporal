package rrtemporal

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tclient "go.temporal.io/sdk/client"
)

func generateTestCertPEM(t *testing.T, serial int64) (certPEM, keyPEM []byte) {
	t.Helper()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: "test-temporal"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)

	keyDER, err := x509.MarshalECPrivateKey(priv)
	require.NoError(t, err)

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func generateTestCertFiles(t *testing.T) (certPath, keyPath string) {
	t.Helper()

	certPEM, keyPEM := generateTestCertPEM(t, 1)

	dir := t.TempDir()
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")

	require.NoError(t, os.WriteFile(certPath, certPEM, 0o600))
	require.NoError(t, os.WriteFile(keyPath, keyPEM, 0o600))

	return certPath, keyPath
}

func TestInitTLS(t *testing.T) {
	t.Parallel()

	certPath, keyPath := generateTestCertFiles(t)

	invalidPEM := filepath.Join(t.TempDir(), "invalid.pem")
	require.NoError(t, os.WriteFile(invalidPEM, []byte("not a valid certificate"), 0o600))

	emptyPEM := filepath.Join(t.TempDir(), "empty.pem")
	require.NoError(t, os.WriteFile(emptyPEM, nil, 0o600))

	cases := []struct {
		name               string
		tlsCfg             *TLS
		wantErrContains    string
		wantRootCAs        bool
		wantClientCertHook bool
		wantServerName     string
	}{
		{
			name:            "invalid root CA PEM returns error",
			tlsCfg:          &TLS{RootCA: invalidPEM},
			wantErrContains: "root CA",
		},
		{
			name:            "empty root CA PEM returns error",
			tlsCfg:          &TLS{RootCA: emptyPEM},
			wantErrContains: "root CA",
		},
		{
			name:               "valid root CA without client cert omits GetClientCertificate",
			tlsCfg:             &TLS{RootCA: certPath, ServerName: "temporal.example"},
			wantRootCAs:        true,
			wantClientCertHook: false,
			wantServerName:     "temporal.example",
		},
		{
			name:               "valid root CA with use_h2c omits GetClientCertificate",
			tlsCfg:             &TLS{RootCA: certPath, Cert: certPath, Key: keyPath, UseH2C: true, ServerName: "proxy.example"},
			wantRootCAs:        true,
			wantClientCertHook: false,
			wantServerName:     "proxy.example",
		},
		{
			name:               "valid root CA with cert and key sets both",
			tlsCfg:             &TLS{RootCA: certPath, Cert: certPath, Key: keyPath, ServerName: "mtls.example"},
			wantRootCAs:        true,
			wantClientCertHook: true,
			wantServerName:     "mtls.example",
		},
		{
			name:               "empty TLS section omits GetClientCertificate",
			tlsCfg:             &TLS{ServerName: "cloud.example"},
			wantRootCAs:        false,
			wantClientCertHook: false,
			wantServerName:     "cloud.example",
		},
		{
			name:               "use_h2c without root CA omits GetClientCertificate",
			tlsCfg:             &TLS{UseH2C: true, ServerName: "h2c.example"},
			wantRootCAs:        false,
			wantClientCertHook: false,
			wantServerName:     "h2c.example",
		},
		{
			name:               "client cert without root CA sets GetClientCertificate",
			tlsCfg:             &TLS{Cert: certPath, Key: keyPath, ServerName: "mtls-sys.example"},
			wantRootCAs:        false,
			wantClientCertHook: true,
			wantServerName:     "mtls-sys.example",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := initTLS(&Config{TLS: tc.tlsCfg})
			if tc.wantErrContains != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErrContains)
				assert.Nil(t, got)
				return
			}

			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, uint16(tls.VersionTLS12), got.MinVersion)
			assert.Equal(t, tc.wantServerName, got.ServerName)
			assert.Equal(t, tls.NoClientCert, got.ClientAuth)
			assert.Nil(t, got.ClientCAs)
			assert.Equal(t, tc.wantRootCAs, got.RootCAs != nil)
			assert.Equal(t, tc.wantClientCertHook, got.GetClientCertificate != nil)

			if tc.wantClientCertHook {
				cert, certErr := got.GetClientCertificate(nil)
				require.NoError(t, certErr)
				require.NotNil(t, cert)
				assert.NotEmpty(t, cert.Certificate)
			}
		})
	}
}

func TestInitTLS_GetClientCertificateReloadsOnDisk(t *testing.T) {
	t.Parallel()

	firstCertPEM, firstKeyPEM := generateTestCertPEM(t, 101)
	secondCertPEM, secondKeyPEM := generateTestCertPEM(t, 202)

	dir := t.TempDir()
	certPath := filepath.Join(dir, "client.pem")
	keyPath := filepath.Join(dir, "client.key")

	require.NoError(t, os.WriteFile(certPath, firstCertPEM, 0o600))
	require.NoError(t, os.WriteFile(keyPath, firstKeyPEM, 0o600))

	got, err := initTLS(&Config{TLS: &TLS{Cert: certPath, Key: keyPath}})
	require.NoError(t, err)
	require.NotNil(t, got.GetClientCertificate)

	firstCert, err := got.GetClientCertificate(nil)
	require.NoError(t, err)
	require.NotEmpty(t, firstCert.Certificate)
	firstLeaf, err := x509.ParseCertificate(firstCert.Certificate[0])
	require.NoError(t, err)
	assert.Equal(t, int64(101), firstLeaf.SerialNumber.Int64())

	require.NoError(t, os.WriteFile(certPath, secondCertPEM, 0o600))
	require.NoError(t, os.WriteFile(keyPath, secondKeyPEM, 0o600))

	secondCert, err := got.GetClientCertificate(nil)
	require.NoError(t, err)
	require.NotEmpty(t, secondCert.Certificate)
	secondLeaf, err := x509.ParseCertificate(secondCert.Certificate[0])
	require.NoError(t, err)
	assert.Equal(t, int64(202), secondLeaf.SerialNumber.Int64())

	require.NoError(t, os.WriteFile(certPath, []byte("invalid-pem"), 0o600))
	require.NoError(t, os.WriteFile(keyPath, []byte("invalid-pem"), 0o600))

	_, err = got.GetClientCertificate(nil)
	require.Error(t, err)
}

func TestConfigInitDefault_TLSAndValidation(t *testing.T) {
	t.Parallel()

	certPath, keyPath := generateTestCertFiles(t)
	missing := filepath.Join(t.TempDir(), "does-not-exist.pem")

	errCases := []struct {
		name        string
		cfg         *Config
		errContains string
	}{
		{
			name:        "tls cert without key",
			cfg:         &Config{TLS: &TLS{Cert: certPath}},
			errContains: "must be set together",
		},
		{
			name:        "tls key without cert",
			cfg:         &Config{TLS: &TLS{Key: keyPath}},
			errContains: "must be set together",
		},
		{
			name:        "tls missing cert file",
			cfg:         &Config{TLS: &TLS{Cert: missing, Key: keyPath}},
			errContains: "public certificate file",
		},
		{
			name:        "tls missing key file",
			cfg:         &Config{TLS: &TLS{Cert: certPath, Key: missing}},
			errContains: "private key file",
		},
		{
			name:        "tls missing root CA file",
			cfg:         &Config{TLS: &TLS{RootCA: missing}},
			errContains: "root CA file",
		},
		{
			name:        "negative cache size",
			cfg:         &Config{CacheSize: -1},
			errContains: "cache_size",
		},
		{
			name:        "unknown metrics driver",
			cfg:         &Config{Metrics: &Metrics{Driver: "otel"}},
			errContains: "driver",
		},
		{
			name:        "unknown prometheus type",
			cfg:         &Config{Metrics: &Metrics{Driver: driverPrometheus, Prometheus: &Prometheus{Type: "gauge"}}},
			errContains: "prometheus.type",
		},
		{
			name:        "negative statsd flush interval",
			cfg:         &Config{Metrics: &Metrics{Driver: driverStatsd, Statsd: &Statsd{FlushInterval: -time.Second}}},
			errContains: "flush_interval",
		},
		{
			name:        "negative statsd flush bytes",
			cfg:         &Config{Metrics: &Metrics{Driver: driverStatsd, Statsd: &Statsd{FlushBytes: -10}}},
			errContains: "flush_bytes",
		},
	}

	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := tc.cfg.InitDefault()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.errContains)
		})
	}

	t.Run("defaults address and accepts valid prometheus histogram", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{
			Metrics: &Metrics{
				Driver:     driverPrometheus,
				Prometheus: &Prometheus{Type: "histogram"},
			},
		}
		require.NoError(t, cfg.InitDefault())
		assert.Equal(t, tclient.DefaultHostPort, cfg.Address)
		assert.Equal(t, 10000, cfg.CacheSize)
		assert.Equal(t, "default", cfg.Namespace)
	})
}

func TestSchemaJSONMatchesConfig(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("schema.json")
	require.NoError(t, err)

	var schema map[string]any
	require.NoError(t, json.Unmarshal(raw, &schema))

	props := schema["properties"].(map[string]any)
	assert.Contains(t, props, "disable_activity_workers")

	tlsSchema := props["tls"].(map[string]any)
	assert.NotContains(t, tlsSchema, "required", "tls key and cert must be optional")
	tlsProps := tlsSchema["properties"].(map[string]any)
	assert.Contains(t, tlsProps, "use_h2c")

	metricsSchema := props["metrics"].(map[string]any)
	oneOf := metricsSchema["oneOf"].([]any)
	require.Len(t, oneOf, 2)

	promBranch := oneOf[0].(map[string]any)
	promProps := promBranch["properties"].(map[string]any)
	assert.Contains(t, promProps, "address")
	assert.Contains(t, promProps, "prefix")
	assert.Contains(t, promProps, "type")
	assert.Contains(t, promProps, "prometheus")

	statsdBranch := oneOf[1].(map[string]any)
	assert.Equal(t, []any{"driver"}, statsdBranch["required"])

	defs := schema["$defs"].(map[string]any)
	statsdDef := defs["Statsd"].(map[string]any)["properties"].(map[string]any)
	assert.Contains(t, statsdDef, "tag_prefix", "tag_prefix must remain in schema for v6 compatibility")
	flushDef := statsdDef["flush_interval"].(map[string]any)
	assert.Equal(t, "300ms", flushDef["default"])
}

func TestClampWorkerHeartbeatInterval(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		input      time.Duration
		want       time.Duration
		wantWarned bool
	}{
		{
			name:  "zero keeps sdk default",
			input: 0,
			want:  0,
		},
		{
			name:       "negative clamps to 1s",
			input:      -5 * time.Second,
			want:       time.Second,
			wantWarned: true,
		},
		{
			name:       "sub-second clamps to 1s",
			input:      500 * time.Millisecond,
			want:       time.Second,
			wantWarned: true,
		},
		{
			name:  "lower bound unchanged",
			input: time.Second,
			want:  time.Second,
		},
		{
			name:  "mid-range unchanged",
			input: 30 * time.Second,
			want:  30 * time.Second,
		},
		{
			name:  "upper bound unchanged",
			input: 60 * time.Second,
			want:  60 * time.Second,
		},
		{
			name:       "above 60s clamps to 60s",
			input:      90 * time.Second,
			want:       60 * time.Second,
			wantWarned: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var logs bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logs, nil))

			got := clampWorkerHeartbeatInterval(tc.input, log)
			assert.Equal(t, tc.want, got)
			if tc.wantWarned {
				assert.NotEmpty(t, logs.String())
			} else {
				assert.Empty(t, logs.String())
			}
		})
	}
}

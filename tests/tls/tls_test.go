package tls

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"tests/helpers"

	"github.com/roadrunner-server/logger/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
)

const (
	tlsClientCertPath = "../env/temporal_tls/certs/client.pem"
	tlsClientKeyPath  = "../env/temporal_tls/certs/client.key"
	tlsRootCAPath     = "../env/temporal_tls/certs/ca.cert"
)

func Test_TLS_MutualAuth(t *testing.T) {
	s := helpers.NewTestServerTLS(t, "../configs/tls/.rr-proto.yaml")

	workflows := helpers.GetWorkflows(t)
	activities := helpers.GetActivities(t)
	assert.Contains(t, workflows, "SimpleWorkflow")
	assert.Contains(t, activities, "SimpleActivity.echo")

	w, err := s.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"SimpleWorkflow",
		"Hello TLS",
	)
	require.NoError(t, err)

	var result string
	require.NoError(t, w.Get(t.Context(), &result))
	assert.Equal(t, "HELLO TLS", result)

	we, err := s.Client.DescribeWorkflow(t.Context(), w.GetID(), w.GetRunID())
	require.NoError(t, err)
	assert.Equal(t, enums.WORKFLOW_EXECUTION_STATUS_COMPLETED, we.Status)
}

func Test_TLS_CustomRootCAAndHistoryLength(t *testing.T) {
	cfgPath := writeTLSConfig(t, fmt.Sprintf(`    key: %q
    cert: %q
    root_ca: %q
    server_name: "tls-sample"`, absPath(t, tlsClientKeyPath), absPath(t, tlsClientCertPath), absPath(t, tlsRootCAPath)))

	s := helpers.NewTestServerTLS(t, cfgPath)

	w, err := s.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"HistoryLengthWorkflow",
	)
	require.NoError(t, err)

	var result []any
	require.NoError(t, w.Get(t.Context(), &result))
	assert.Equal(t, []any{3.0, 8.0, 8.0, 15.0}, result)

	we, err := s.Client.DescribeWorkflow(t.Context(), w.GetID(), w.GetRunID())
	require.NoError(t, err)
	assert.Equal(t, enums.WORKFLOW_EXECUTION_STATUS_COMPLETED, we.Status)
}

func Test_TLS_ClientAuthTypes(t *testing.T) {
	cases := []struct {
		name     string
		authType string
	}{
		{name: "no_client_cert", authType: "no_client_cert"},
		{name: "require_and_verify_client_cert", authType: "require_and_verify_client_cert"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := writeTLSConfig(t, fmt.Sprintf(`    key: %q
    cert: %q
    root_ca: %q
    client_auth_type: %q
    server_name: "tls-sample"`, absPath(t, tlsClientKeyPath), absPath(t, tlsClientCertPath), absPath(t, tlsRootCAPath), tc.authType))

			s := helpers.NewTestServerTLS(t, cfgPath)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"EmptyWorkflow",
				"Hello World",
			)
			require.NoError(t, err)

			var result int
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, 42, result)
		})
	}
}

func Test_TLS_CertificateReload(t *testing.T) {
	dir := t.TempDir()
	certFile := copyFileToDir(t, tlsClientCertPath, dir, "client.pem")
	keyFile := copyFileToDir(t, tlsClientKeyPath, dir, "client.key")
	caFile := copyFileToDir(t, tlsRootCAPath, dir, "ca.cert")

	cfgPath := writeTLSConfig(t, fmt.Sprintf(`    key: %q
    cert: %q
    root_ca: %q
    server_name: "tls-sample"`, keyFile, certFile, caFile))

	s := helpers.NewTestServerTLS(t, cfgPath)

	w1, err := s.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"EmptyWorkflow",
		"before reload",
	)
	require.NoError(t, err)

	var first int
	require.NoError(t, w1.Get(t.Context(), &first))
	assert.Equal(t, 42, first)

	s.Stop()

	// Rewrite the certificate and key files on disk and start a fresh server to verify GetClientCertificate reloads them.
	copyFileToDir(t, tlsClientCertPath, dir, "client.pem")
	copyFileToDir(t, tlsClientKeyPath, dir, "client.key")

	s2 := helpers.NewTestServerTLS(t, cfgPath)

	w2, err := s2.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"SimpleWorkflow",
		"after reload",
	)
	require.NoError(t, err)

	var second string
	require.NoError(t, w2.Get(t.Context(), &second))
	assert.Equal(t, "AFTER RELOAD", second)
}

func Test_TLS_InvalidRootCAPEM_FailsInit(t *testing.T) {
	dir := t.TempDir()
	badCA := filepath.Join(dir, "bad-ca.cert")
	require.NoError(t, os.WriteFile(badCA, []byte("not-a-valid-pem-certificate"), 0o600))

	cfgPath := writeTLSConfig(t, fmt.Sprintf(`    root_ca: %q
    server_name: "tls-sample"`, badCA))

	_, err := helpers.InitContainer(cfgPath, &logger.Plugin{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to append root CA certificate")
}

func Test_TLS_UnpairedCertOrKey_FailsInit(t *testing.T) {
	dir := t.TempDir()
	dummyCert := filepath.Join(dir, "client.pem")
	dummyKey := filepath.Join(dir, "client.key")
	require.NoError(t, os.WriteFile(dummyCert, []byte("cert"), 0o600))
	require.NoError(t, os.WriteFile(dummyKey, []byte("key"), 0o600))

	cases := []struct {
		name     string
		tlsBlock string
	}{
		{
			name:     "cert without key",
			tlsBlock: fmt.Sprintf(`    cert: %q`, dummyCert),
		},
		{
			name:     "key without cert",
			tlsBlock: fmt.Sprintf(`    key: %q`, dummyKey),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := writeTLSConfig(t, tc.tlsBlock)
			_, err := helpers.InitContainer(cfgPath, &logger.Plugin{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "temporal.tls.key and temporal.tls.cert must be set together")
		})
	}
}

func Test_TLS_HandshakeFailures_FailServe(t *testing.T) {
	cases := []struct {
		name     string
		tlsBlock string
	}{
		{
			name: "wrong server_name",
			tlsBlock: fmt.Sprintf(`    key: %q
    cert: %q
    root_ca: %q
    server_name: "wrong-host"`, absPath(t, tlsClientKeyPath), absPath(t, tlsClientCertPath), absPath(t, tlsRootCAPath)),
		},
		{
			name: "missing client cert on mTLS server",
			tlsBlock: fmt.Sprintf(`    root_ca: %q
    server_name: "tls-sample"`, absPath(t, tlsRootCAPath)),
		},
		{
			name: "use_h2c omits client cert on mTLS server",
			tlsBlock: fmt.Sprintf(`    root_ca: %q
    server_name: "tls-sample"
    use_h2c: true`, absPath(t, tlsRootCAPath)),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := writeTLSConfig(t, tc.tlsBlock)

			container, err := helpers.InitContainer(cfgPath, &logger.Plugin{})
			require.NoError(t, err)
			defer func() {
				_ = container.Stop()
			}()

			errCh, serveErr := container.Serve()
			if serveErr != nil {
				return
			}

			select {
			case res := <-errCh:
				require.Error(t, res.Error)
			case <-time.After(15 * time.Second):
				t.Fatal("expected Serve to fail TLS handshake against mTLS server")
			}
		})
	}
}

func writeTLSConfig(t *testing.T, tlsBlock string) string {
	t.Helper()

	workerPath := absPath(t, "../php_test_files/worker.php")
	content := fmt.Sprintf(`version: '3'

rpc:
  listen: tcp://127.0.0.1:0

server:
  command: "php %s"

temporal:
  address: "127.0.0.1:7233"
  cache_size: 100
  activities:
    num_workers: 2
  tls:
%s

logs:
  mode: development
  level: debug
`, workerPath, tlsBlock)

	cfgPath := filepath.Join(t.TempDir(), ".rr-tls.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(content), 0o600))
	return cfgPath
}

func absPath(t *testing.T, rel string) string {
	t.Helper()

	abs, err := filepath.Abs(rel)
	require.NoError(t, err)
	return abs
}

func copyFileToDir(t *testing.T, src, dir, name string) string {
	t.Helper()

	data, err := os.ReadFile(src)
	require.NoError(t, err)

	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, root.Close())
	}()

	require.NoError(t, root.WriteFile(name, data, 0o600))
	return filepath.Join(dir, name)
}

package tests

import (
	"os"
	"path/filepath"
	"testing"
	"tests/helpers"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
)

func Test_CustomInterceptor(t *testing.T) {
	filterCfgPath := writeInterceptorFilterConfig(t)

	tests := []struct {
		name      string
		config    string
		ordered   bool
		wantCalls []string
	}{
		{
			name:    "default config runs all registered interceptors",
			config:  "../configs/.rr-proto.yaml",
			ordered: false,
			wantCalls: []string{
				"activity:first:SimpleActivity.echo",
				"activity:second:SimpleActivity.echo",
			},
		},
		{
			name:    "interceptor order config enforces configured sequence",
			config:  "../configs/.rr-interceptor-order.yaml",
			ordered: true,
			wantCalls: []string{
				"activity:second:SimpleActivity.echo",
				"activity:first:SimpleActivity.echo",
			},
		},
		{
			name:    "interceptor list excludes unlisted plugins",
			config:  filterCfgPath,
			ordered: true,
			wantCalls: []string{
				"activity:second:SimpleActivity.echo",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := &helpers.InterceptorCallRecorder{}
			first := helpers.NewFirstInterceptorPlugin(recorder)
			second := helpers.NewSecondInterceptorPlugin(recorder)

			s := helpers.NewTestServerWithPlugins(t, tt.config, first, second)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"SimpleWorkflow",
				"test-input",
			)
			require.NoError(t, err)

			var result string
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "TEST-INPUT", result)

			we, err := s.Client.DescribeWorkflow(t.Context(), w.GetID(), w.GetRunID())
			require.NoError(t, err)
			assert.Equal(t, enums.WORKFLOW_EXECUTION_STATUS_COMPLETED, we.Status)

			if tt.ordered {
				assert.Equal(t, tt.wantCalls, recorder.Calls())
			} else {
				assert.ElementsMatch(t, tt.wantCalls, recorder.Calls())
			}
		})
	}
}

func writeInterceptorFilterConfig(t *testing.T) string {
	t.Helper()

	workerPath, err := filepath.Abs("../php_test_files/worker.php")
	require.NoError(t, err)

	content := "version: '3'\n\nrpc:\n  listen: tcp://127.0.0.1:6001\n\nserver:\n  command: \"php " + workerPath + "\"\n\ntemporal:\n  address: \"127.0.0.1:7233\"\n  cache_size: 10\n  interceptors:\n    - \"" + helpers.SecondInterceptorName + "\"\n  activities:\n    num_workers: 4\n\nlogs:\n  mode: development\n  level: debug\n"
	cfgPath := filepath.Join(t.TempDir(), ".rr-interceptor-filter.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(content), 0o600))
	return cfgPath
}

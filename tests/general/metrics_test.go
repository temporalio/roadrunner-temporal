package tests

import (
	"context"
	"io"
	"net/http"
	"testing"
	"tests/helpers"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
)

func Test_SimpleWorkflowMetrics(t *testing.T) {
	tests := []struct {
		name   string
		config string
	}{
		{name: "default driver", config: "../configs/.rr-metrics.yaml"},
		{name: "prometheus driver", config: "../configs/.rr-metrics-prom-new.yaml"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, tt.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"WithChildStubWorkflow",
				"Hello World",
			)
			require.NoError(t, err)

			var result string
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "Child: CHILD HELLO WORLD", result)

			we, err := s.Client.DescribeWorkflow(t.Context(), w.GetID(), w.GetRunID())
			require.NoError(t, err)
			assert.Equal(t, enums.WORKFLOW_EXECUTION_STATUS_COMPLETED, we.Status)

			metrics, err := scrapePrometheusMetrics(t.Context())
			require.NoError(t, err)

			assert.Contains(t, metrics, "request_attempt")
			assert.Contains(t, metrics, "schedule_to_start_latency")
			assert.Contains(t, metrics, "long_request_attempt")
			assert.Contains(t, metrics, "long_request_latency")
			assert.Contains(t, metrics, "long_request_latency_attempt")
			assert.Contains(t, metrics, "poller_start")
			assert.Contains(t, metrics, "request_latency_attempt")
			assert.Contains(t, metrics, "sticky_cache_size")
			assert.Contains(t, metrics, "worker_start")
			assert.Contains(t, metrics, "workflow_endtoend_latency")
			assert.Contains(t, metrics, "workflow_task_execution_latency")
			assert.Contains(t, metrics, "workflow_task_execution_latency_sum")
			assert.Contains(t, metrics, "samples_rr_activities_pool_queue_size")
			assert.Contains(t, metrics, "samples_rr_workflows_pool_queue_size")

			assert.Contains(t, metrics, "workflow_task_queue_poll_succeed")
			assert.Contains(t, metrics, "workflow_task_replay_latency")
			assert.Contains(t, metrics, "workflow_task_schedule_to_start_latency")
		})
	}
}

func Test_SimpleWorkflowMetricsStatsdNewDriver(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-metrics-statsd.yaml")

	w, err := s.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"WithChildStubWorkflow",
		"Hello World",
	)
	require.NoError(t, err)

	var result string
	require.NoError(t, w.Get(t.Context(), &result))
	assert.Equal(t, "Child: CHILD HELLO WORLD", result)

	we, err := s.Client.DescribeWorkflow(t.Context(), w.GetID(), w.GetRunID())
	require.NoError(t, err)
	assert.Equal(t, enums.WORKFLOW_EXECUTION_STATUS_COMPLETED, we.Status)

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		metrics, statsErr := helpers.GetStatsd(t.Context())
		require.NoError(collect, statsErr)

		assert.Contains(collect, metrics, "request_attempt")
		assert.Contains(collect, metrics, "long_request_attempt")
		assert.Contains(collect, metrics, "poller_start")
		assert.Contains(collect, metrics, "worker_start")
		assert.Contains(collect, metrics, "workflow_task_queue_poll_succeed")
	}, 15*time.Second, 200*time.Millisecond)
}

func scrapePrometheusMetrics(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:9095/metrics", nil)
	if err != nil {
		return "", err
	}

	r, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = r.Body.Close()
	}()

	b, err := io.ReadAll(r.Body)
	if err != nil {
		return "", err
	}

	return string(b), nil
}

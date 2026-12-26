package tests

import (
	"io"
	"net/http"
	"testing"
	"time"

	"tests/helpers"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"
)

func Test_DisabledActivityWorkers(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-disable-activity-worker.yaml")

	assert.Len(t, helpers.GetWorkers(t), 1)

	assertStatusOK(t, "http://127.0.0.1:35545/health?plugin=temporal")
	assertStatusOK(t, "http://127.0.0.1:35545/ready?plugin=temporal")

	w, err := s.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"QueryWorkflow",
		"Hello World",
	)
	require.NoError(t, err)

	require.NoError(t, s.Client.SignalWorkflow(t.Context(), w.GetID(), w.GetRunID(), "add", 88))

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		v, qerr := s.Client.QueryWorkflow(t.Context(), w.GetID(), w.GetRunID(), "get", nil)
		require.NoError(collect, qerr)
		var r int
		require.NoError(collect, v.Get(&r))
		assert.Equal(collect, 88, r)
	}, 10*time.Second, 100*time.Millisecond)

	var r int
	require.NoError(t, w.Get(t.Context(), &r))
	assert.Equal(t, 88, r)
}

func assertStatusOK(t *testing.T, url string) {
	t.Helper()

	httpClient := &http.Client{Timeout: 5 * time.Second}
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		require.NoError(collect, err)
		resp, err := httpClient.Do(req)
		require.NoError(collect, err)
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		require.NoError(collect, err)
		assert.Equal(collect, `[{"plugin_name":"temporal","error_message":"","status_code":200}]`, string(body))
		assert.Equal(collect, http.StatusOK, resp.StatusCode)
	}, 10*time.Second, 100*time.Millisecond)
}

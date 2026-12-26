package tests

import (
	"context"
	"fmt"
	"testing"
	"time"

	"tests/helpers"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
)

func Test_ResetWorkerWorkflow(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	workflowOptions := client.StartWorkflowOptions{
		TaskQueue:                "default",
		WorkflowExecutionTimeout: 20 * time.Second,
	}

	w, err := s.Client.ExecuteWorkflow(
		t.Context(),
		workflowOptions,
		"ResetWorkerWorkflow",
		15,
	)
	require.NoError(t, err)

	waitForHistoryEvent(t, s.Client, w, enums.EVENT_TYPE_TIMER_STARTED)

	// Trigger the query that exits the PHP worker so the query times out.
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	_, err = s.Client.QueryWorkflow(ctx, w.GetID(), w.GetRunID(), "die", 1)
	cancel()
	require.Error(t, err)

	ctx, cancel = context.WithTimeout(t.Context(), 5*time.Second)
	err = s.Client.CancelWorkflow(ctx, w.GetID(), w.GetRunID())
	cancel()
	require.NoError(t, err)

	resultCtx, resultCancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer resultCancel()

	var result any
	assert.Error(t, w.Get(resultCtx, &result))

	ctx, cancel = context.WithTimeout(t.Context(), 10*time.Second)
	we, err := s.Client.DescribeWorkflow(ctx, w.GetID(), w.GetRunID())
	cancel()
	require.NoError(t, err)
	assert.Equal(t, enums.WORKFLOW_EXECUTION_STATUS_CANCELED, we.Status)
}

// Test_WorkerStopTimeoutFromPHP verifies that the WorkerStopTimeout set by PHP reaches Temporal worker options.
func Test_WorkerStopTimeoutFromPHP(t *testing.T) {
	oLogger := helpers.NewTestServerWithLogObserver(t, "../configs/.rr-worker-stop-timeout.yaml")

	entries := oLogger.FilterMessageSnippet("worker info").All()
	require.Len(t, entries, 1)
	assert.Contains(t, fmt.Sprintf("%+v", entries[0].Attrs["worker_info"]), "WorkerStopTimeout:10s")
}

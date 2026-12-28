package tests

import (
	"context"
	"path/filepath"
	"testing"
	"tests/helpers"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
)

func Test_RPC_Methods(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	w, err := s.Client.ExecuteWorkflow(
		ctx,
		client.StartWorkflowOptions{TaskQueue: "default"},
		"HistoryLengthWorkflow",
	)
	require.NoError(t, err)

	var result any
	require.NoError(t, w.Get(ctx, &result))
	assert.Equal(t, []any{3.0, 8.0, 8.0, 15.0}, result)

	we, err := s.Client.DescribeWorkflow(ctx, w.GetID(), w.GetRunID())
	require.NoError(t, err)
	assert.Equal(t, enums.WORKFLOW_EXECUTION_STATUS_COMPLETED, we.Status)

	tmp := filepath.Join(t.TempDir(), "replay.json")
	t.Run("downloadWFHistory", helpers.DownloadWFHistory("127.0.0.1:6001", w.GetID(), w.GetRunID(), "HistoryLengthWorkflow", tmp))
	t.Run("replayFromJSON", helpers.ReplayFromJSON("127.0.0.1:6001", tmp, "HistoryLengthWorkflow"))
}

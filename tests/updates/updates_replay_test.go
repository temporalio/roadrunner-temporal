package updates

import (
	"context"
	"path/filepath"
	"testing"
	"tests/helpers"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
)

func TestUpdatesReplay(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	w, err := s.Client.ExecuteWorkflow(
		ctx,
		client.StartWorkflowOptions{TaskQueue: "default"},
		updateGreetWF,
	)
	require.NoError(t, err)

	handle, err := s.Client.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		RunID:        w.GetRunID(),
		WorkflowID:   w.GetID(),
		UpdateName:   addNameM,
		Args:         []any{"John Doe"},
		WaitForStage: client.WorkflowUpdateStageAccepted,
	})
	require.NoError(t, err)

	var result string
	require.NoError(t, handle.Get(ctx, &result))
	require.Equal(t, "Hello, John Doe!", result)

	require.NoError(t, s.Client.SignalWorkflow(ctx, w.GetID(), w.GetRunID(), exitSig, nil))
	require.NoError(t, w.Get(ctx, nil))

	s.AssertContainsEvent(t, w, func(event *history.HistoryEvent) bool {
		return event.EventType == enums.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED
	})

	we, err := s.Client.DescribeWorkflow(ctx, w.GetID(), w.GetRunID())
	require.NoError(t, err)
	assert.Equal(t, enums.WORKFLOW_EXECUTION_STATUS_COMPLETED, we.Status)

	tmp := filepath.Join(t.TempDir(), "replay.json")
	t.Run("downloadWFHistory", helpers.DownloadWFHistory("127.0.0.1:6001", w.GetID(), w.GetRunID(), updateGreetWF, tmp))
	t.Run("replayFromJSON", helpers.ReplayFromJSON("127.0.0.1:6001", tmp, updateGreetWF))
}

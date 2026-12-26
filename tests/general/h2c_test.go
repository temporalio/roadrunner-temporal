package tests

import (
	"context"
	"testing"
	"time"

	"tests/helpers"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
)

func Test_H2CWithoutCerts(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-h2c.yaml")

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
}

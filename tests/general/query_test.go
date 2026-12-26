package tests

import (
	"context"
	"os"
	"testing"
	"time"

	"tests/helpers"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
)

func Test_ListQueriesProto(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	w, err := s.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"QueryWorkflow",
		"Hello World",
	)
	require.NoError(t, err)

	waitForHistoryEvent(t, s.Client, w, enums.EVENT_TYPE_TIMER_STARTED)

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	v, err := s.Client.QueryWorkflow(ctx, w.GetID(), w.GetRunID(), "error", -1)
	cancel()
	assert.Nil(t, v)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "KnownQueryTypes=[get]")

	var r int
	ctx, cancel = context.WithTimeout(t.Context(), time.Minute)
	require.NoError(t, w.Get(ctx, &r))
	cancel()
	assert.Equal(t, 0, r)

	workers := helpers.GetWorkers(t)
	require.Len(t, workers, 5)

	for i := range workers {
		proc, errF := os.FindProcess(int(workers[i].Pid))
		require.NoError(t, errF)
		_ = proc.Kill()
	}

	// Poll until workers recover and the query returns the expected error.
	// On slow CI runners, worker recovery can take over 60 seconds.
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		qCtx, qCancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer qCancel()
		qv, qerr := s.Client.QueryWorkflow(qCtx, w.GetID(), w.GetRunID(), "error", -1)
		assert.Nil(collect, qv)
		assert.Error(collect, qerr)
		if qerr != nil {
			assert.Contains(collect, qerr.Error(), "KnownQueryTypes=[get]")
		}
	}, 2*time.Minute, 3*time.Second)

	ctx, cancel = context.WithTimeout(t.Context(), time.Minute)
	require.NoError(t, w.Get(ctx, &r))
	cancel()
	assert.Equal(t, 0, r)
}

func Test_GetQueryProto(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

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

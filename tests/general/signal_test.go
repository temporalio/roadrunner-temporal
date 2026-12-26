package tests

import (
	"context"
	"testing"
	"tests/helpers"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
)

const (
	signalStr = "signaled-"
	addStr    = "add"
)

func Test_SignalsWithoutSignalsProto(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	w, err := s.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"SimpleSignaledWorkflow",
		"Hello World",
	)
	require.NoError(t, err)

	var result int
	require.NoError(t, w.Get(t.Context(), &result))
	assert.Equal(t, 0, result)
}

func Test_SendSignalDuringTimerProto(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	w, err := s.Client.SignalWithStartWorkflow(
		t.Context(),
		signalStr+uuid.New().String(),
		addStr,
		10,
		client.StartWorkflowOptions{TaskQueue: "default"},
		"SimpleSignaledWorkflow",
	)
	require.NoError(t, err)

	require.NoError(t, s.Client.SignalWorkflow(t.Context(), w.GetID(), w.GetRunID(), addStr, -1))

	var result int
	require.NoError(t, w.Get(t.Context(), &result))
	assert.Equal(t, 9, result)

	s.AssertContainsEvent(t, w, isAddSignal)
}

func Test_SendSignalBeforeCompletingWorkflowProto(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	w, err := s.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"SimpleSignaledWorkflowWithSleep",
	)
	require.NoError(t, err)

	// Send the signal while the 5s workflow timer is running, before the sleep(1) phase.
	waitForHistoryEvent(t, s.Client, w, enums.EVENT_TYPE_TIMER_STARTED)
	require.NoError(t, s.Client.SignalWorkflow(t.Context(), w.GetID(), w.GetRunID(), addStr, -1))

	var result int
	require.NoError(t, w.Get(t.Context(), &result))
	assert.Equal(t, -1, result)

	s.AssertContainsEvent(t, w, isAddSignal)
}

func Test_RuntimeSignalProto(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	w, err := s.Client.SignalWithStartWorkflow(
		t.Context(),
		signalStr+uuid.New().String(),
		addStr,
		-1,
		client.StartWorkflowOptions{TaskQueue: "default"},
		"RuntimeSignalWorkflow",
	)
	require.NoError(t, err)

	var result int
	require.NoError(t, w.Get(t.Context(), &result))
	assert.Equal(t, -1, result)

	s.AssertContainsEvent(t, w, isAddSignal)
}

func Test_SignalStepsProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()

			w, err := s.Client.ExecuteWorkflow(
				ctx,
				client.StartWorkflowOptions{TaskQueue: "default"},
				"WorkflowWithSignaledSteps",
			)
			require.NoError(t, err)

			require.NoError(t, s.Client.SignalWorkflow(ctx, w.GetID(), w.GetRunID(), "begin", true))
			require.NoError(t, s.Client.SignalWorkflow(ctx, w.GetID(), w.GetRunID(), "next1", true))

			v, err := s.Client.QueryWorkflow(ctx, w.GetID(), w.GetRunID(), "value", nil)
			require.NoError(t, err)

			var r int
			require.NoError(t, v.Get(&r))
			assert.Equal(t, 2, r)

			require.NoError(t, s.Client.SignalWorkflow(ctx, w.GetID(), w.GetRunID(), "next2", true))

			v, err = s.Client.QueryWorkflow(ctx, w.GetID(), w.GetRunID(), "value", nil)
			require.NoError(t, err)

			require.NoError(t, v.Get(&r))
			assert.Equal(t, 3, r)

			var result int
			require.NoError(t, w.Get(ctx, &result))
			assert.Equal(t, 3, result)
		})
	}
}

func isAddSignal(e *history.HistoryEvent) bool {
	a, ok := e.Attributes.(*history.HistoryEvent_WorkflowExecutionSignaledEventAttributes)
	return ok && a.WorkflowExecutionSignaledEventAttributes.GetSignalName() == addStr
}

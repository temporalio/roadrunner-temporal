package tests

import (
	"testing"
	"tests/helpers"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
)

func waitForHistoryEvent(t *testing.T, c client.Client, w client.WorkflowRun, eventType enums.EventType) {
	t.Helper()

	require.Eventually(t, func() bool {
		iter := c.GetWorkflowHistory(
			t.Context(),
			w.GetID(),
			w.GetRunID(),
			false,
			enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT,
		)
		for iter.HasNext() {
			ev, err := iter.Next()
			if err != nil {
				return false
			}
			if ev.GetEventType() == eventType {
				return true
			}
		}
		return false
	}, 15*time.Second, 50*time.Millisecond, "timed out waiting for event %s", eventType)
}

func Test_SimpleWorkflowCancelProto(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	w, err := s.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"SimpleSignaledWorkflow",
	)
	require.NoError(t, err)

	waitForHistoryEvent(t, s.Client, w, enums.EVENT_TYPE_TIMER_STARTED)
	require.NoError(t, s.Client.CancelWorkflow(t.Context(), w.GetID(), w.GetRunID()))

	var result any
	assert.Error(t, w.Get(t.Context(), &result))

	we, err := s.Client.DescribeWorkflow(t.Context(), w.GetID(), w.GetRunID())
	require.NoError(t, err)
	assert.Equal(t, enums.WORKFLOW_EXECUTION_STATUS_CANCELED, we.Status)
}

func Test_CancellableWorkflowScopeProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"CanceledScopeWorkflow",
				"Hello World",
			)
			require.NoError(t, err)

			var result string
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "yes", result)

			s.AssertContainsEvent(t, w, func(event *history.HistoryEvent) bool {
				return event.EventType == enums.EVENT_TYPE_TIMER_CANCELED
			})

			s.AssertNotContainsEvent(t, w, func(event *history.HistoryEvent) bool {
				return event.EventType == enums.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED
			})
		})
	}
}

func Test_CanceledWorkflowProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"CanceledWorkflow",
				"Hello World",
			)
			require.NoError(t, err)

			// Wait until the workflow task starts, then cancel while the 2s slow activity is running.
			waitForHistoryEvent(t, s.Client, w, enums.EVENT_TYPE_WORKFLOW_TASK_STARTED)
			time.Sleep(500 * time.Millisecond)

			require.NoError(t, s.Client.CancelWorkflow(t.Context(), w.GetID(), w.GetRunID()))

			var result any
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "CANCELED", result)
		})
	}
}

func Test_CanceledWithCompensationWorkflowProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"CanceledWithCompensationWorkflow",
				"Hello World",
			)
			require.NoError(t, err)

			require.NoError(t, s.Client.CancelWorkflow(t.Context(), w.GetID(), w.GetRunID()))

			var result any
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "OK", result)

			e, err := s.Client.QueryWorkflow(t.Context(), w.GetID(), w.GetRunID(), "getStatus")
			require.NoError(t, err)
			require.NotNil(t, e)

			trace := make([]string, 0)
			require.NoError(t, e.Get(&trace))
			assert.Equal(
				t,
				[]string{
					"yield",
					"rollback",
					"captured retry",
					"captured promise on canceled",
					"START rollback",
					"WAIT ROLLBACK",
					"RESULT (ROLLBACK)",
					"DONE rollback",
					"COMPLETE rollback",
					"result: OK",
				},
				trace,
			)
		})
	}
}

func Test_CanceledNestedWorkflowProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"CanceledNestedWorkflow",
			)
			require.NoError(t, err)

			waitForHistoryEvent(t, s.Client, w, enums.EVENT_TYPE_TIMER_STARTED)
			require.NoError(t, s.Client.CancelWorkflow(t.Context(), w.GetID(), w.GetRunID()))

			var result any
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "CANCELED", result)

			e, err := s.Client.QueryWorkflow(t.Context(), w.GetID(), w.GetRunID(), "getStatus")
			require.NoError(t, err)

			trace := make([]string, 0)
			require.NoError(t, e.Get(&trace))
			assert.Equal(
				t,
				[]string{
					"begin",
					"first scope",
					"second scope",
					"close second scope",
					"close first scope",
					"second scope canceled",
					"first scope canceled",
					"close process",
				},
				trace,
			)
		})
	}
}

func Test_CanceledNSingleScopeWorkflowProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"CanceledSingleScopeWorkflow",
			)
			require.NoError(t, err)

			// Wait until the workflow task starts, then cancel while the 2s slow activity is running.
			waitForHistoryEvent(t, s.Client, w, enums.EVENT_TYPE_WORKFLOW_TASK_STARTED)
			time.Sleep(500 * time.Millisecond)

			require.NoError(t, s.Client.CancelWorkflow(t.Context(), w.GetID(), w.GetRunID()))

			var result any
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "OK", result)

			e, err := s.Client.QueryWorkflow(t.Context(), w.GetID(), w.GetRunID(), "getStatus")
			require.NoError(t, err)

			trace := make([]string, 0)
			require.NoError(t, e.Get(&trace))
			assert.Equal(
				t,
				[]string{
					"start",
					"in scope",
					"on cancel",
					"captured in scope",
					"captured in process",
				},
				trace,
			)
		})
	}
}

func Test_CanceledMidflightWorkflowProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"CanceledMidflightWorkflow",
			)
			require.NoError(t, err)
			require.NotNil(t, w)

			var result any
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "OK", result)

			e, err := s.Client.QueryWorkflow(t.Context(), w.GetID(), w.GetRunID(), "getStatus")
			require.NoError(t, err)
			require.NotNil(t, e)

			trace := make([]string, 0)
			require.NoError(t, e.Get(&trace))
			assert.Equal(
				t,
				[]string{
					"start",
					"in scope",
					"on cancel",
					"done cancel",
				},
				trace,
			)

			s.AssertNotContainsEvent(t, w, func(event *history.HistoryEvent) bool {
				return event.EventType == enums.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED
			})
		})
	}
}

func Test_CancelSignaledChildWorkflowProto(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	w, err := s.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"CancelSignaledChildWorkflow",
	)
	require.NoError(t, err)

	var result any
	require.NoError(t, w.Get(t.Context(), &result))
	assert.Equal(t, "canceled ok", result)

	e, err := s.Client.QueryWorkflow(t.Context(), w.GetID(), w.GetRunID(), "getStatus")
	require.NoError(t, err)

	trace := make([]string, 0)
	require.NoError(t, e.Get(&trace))
	assert.Equal(
		t,
		[]string{
			"start",
			"child started",
			"child signaled",
			"scope canceled",
			"process done",
		},
		trace,
	)

	s.AssertContainsEvent(t, w, func(event *history.HistoryEvent) bool {
		return event.EventType == enums.EVENT_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION_INITIATED
	})
}

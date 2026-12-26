package updates

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"tests/helpers"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/history/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
)

const (
	awaitWithTimeoutM = "awaitWithTimeout"
	awaitM            = "await"
	resolveValueM     = "resolveValue"
	// queryResult
	getValueQuery = "getValue"
	// WF names
	awaitsUpdateGreetWF = "AwaitsUpdate.greet"
)

func cleanupWorkflowExecution(t *testing.T, s *helpers.TestServer, w client.WorkflowRun) {
	t.Helper()

	// Use context.Background because t.Context is canceled before t.Cleanup runs.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_, err := s.Client.WorkflowService().DeleteWorkflowExecution(ctx, &workflowservice.DeleteWorkflowExecutionRequest{
			Namespace: "default",
			WorkflowExecution: &common.WorkflowExecution{
				WorkflowId: w.GetID(),
				RunId:      w.GetRunID(),
			},
		})
		require.NoError(t, err)
	})
}

func Test_Updates_AwaitWithTimeout(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	w, err := s.Client.ExecuteWorkflow(
		ctx,
		client.StartWorkflowOptions{TaskQueue: "default"},
		awaitsUpdateGreetWF,
	)
	require.NoError(t, err)
	cleanupWorkflowExecution(t, s, w)

	handle, err := s.Client.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		RunID:        w.GetRunID(),
		WorkflowID:   w.GetID(),
		UpdateName:   awaitWithTimeoutM,
		Args:         []any{"key", 1, "fallback"},
		WaitForStage: client.WorkflowUpdateStageAccepted,
	})
	require.NoError(t, err)

	var result string
	require.NoError(t, handle.Get(ctx, &result))
	require.Equal(t, "fallback", result)

	require.NoError(t, s.Client.SignalWorkflow(ctx, w.GetID(), w.GetRunID(), exitSig, nil))

	var wfResult map[string]any
	require.NoError(t, w.Get(ctx, &wfResult))
	require.Equal(t, map[string]any{"key": "fallback"}, wfResult)

	s.AssertContainsEvent(t, w, func(event *history.HistoryEvent) bool {
		return event.EventType == enums.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED
	})
}

func Test_Updates_AwaitAndResolveWithQuery(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	w, err := s.Client.ExecuteWorkflow(
		ctx,
		client.StartWorkflowOptions{TaskQueue: "default"},
		awaitsUpdateGreetWF,
	)
	require.NoError(t, err)
	cleanupWorkflowExecution(t, s, w)

	accepted := make(chan struct{})
	awaitErrCh := make(chan error, 1)

	var wg sync.WaitGroup
	wg.Go(func() {
		handle, err2 := s.Client.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
			RunID:        w.GetRunID(),
			WorkflowID:   w.GetID(),
			UpdateName:   awaitM,
			Args:         []any{"key"},
			WaitForStage: client.WorkflowUpdateStageAccepted,
		})
		close(accepted)
		if err2 != nil {
			awaitErrCh <- fmt.Errorf("await update failed: %w", err2)
			return
		}

		var result string
		if err2 = handle.Get(ctx, &result); err2 != nil {
			awaitErrCh <- fmt.Errorf("await update get failed: %w", err2)
			return
		}
		if result != "resolved" {
			awaitErrCh <- fmt.Errorf("unexpected await result: got %q, want %q", result, "resolved")
			return
		}
		awaitErrCh <- nil
	})

	<-accepted

	queryResult, err := s.Client.QueryWorkflow(ctx, w.GetID(), w.GetRunID(), getValueQuery, "key")
	require.NoError(t, err)

	var queryRes string
	require.NoError(t, queryResult.Get(&queryRes))
	require.Equal(t, "", queryRes)

	handle, err := s.Client.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		RunID:        w.GetRunID(),
		WorkflowID:   w.GetID(),
		UpdateName:   resolveValueM,
		Args:         []any{"key", "resolved"},
		WaitForStage: client.WorkflowUpdateStageAccepted,
	})
	require.NoError(t, err)

	var resultaw string
	require.NoError(t, handle.Get(ctx, &resultaw))
	require.Equal(t, "resolved", resultaw)

	wg.Wait()
	require.NoError(t, <-awaitErrCh)

	queryResult2, err := s.Client.QueryWorkflow(ctx, w.GetID(), w.GetRunID(), getValueQuery, "key")
	require.NoError(t, err)

	var queryRes2 string
	require.NoError(t, queryResult2.Get(&queryRes2))
	require.Equal(t, "resolved", queryRes2)

	require.NoError(t, s.Client.SignalWorkflow(ctx, w.GetID(), w.GetRunID(), exitSig, nil))

	var wfResult map[string]any
	require.NoError(t, w.Get(ctx, &wfResult))
	require.Equal(t, map[string]any{"key": "resolved"}, wfResult)

	s.AssertContainsEvent(t, w, func(event *history.HistoryEvent) bool {
		return event.EventType == enums.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED
	})
}

func Test_Updates_ConcurrentAwaitAndResolve(t *testing.T) {
	cases := []struct {
		name  string
		value func(i int) string
	}{
		{
			name:  "same value for all keys",
			value: func(int) string { return "resolved" },
		},
		{
			name:  "distinct value per key",
			value: func(i int) string { return fmt.Sprintf("resolved-%d", i) },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const numKeys = 5

			s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()

			w, err := s.Client.ExecuteWorkflow(
				ctx,
				client.StartWorkflowOptions{TaskQueue: "default"},
				awaitsUpdateGreetWF,
			)
			require.NoError(t, err)
			cleanupWorkflowExecution(t, s, w)

			errCh := make(chan error, numKeys*2)
			var acceptWG sync.WaitGroup
			var doneWG sync.WaitGroup

			acceptWG.Add(numKeys)
			for i := range numKeys {
				key := fmt.Sprintf("key-%d", i)
				want := tc.value(i)
				doneWG.Go(func() {
					handle, err2 := s.Client.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
						RunID:        w.GetRunID(),
						WorkflowID:   w.GetID(),
						UpdateName:   awaitM,
						Args:         []any{key},
						WaitForStage: client.WorkflowUpdateStageAccepted,
					})
					acceptWG.Done()
					if err2 != nil {
						errCh <- fmt.Errorf("await %s failed: %w", key, err2)
						return
					}

					var result string
					if err2 = handle.Get(ctx, &result); err2 != nil {
						errCh <- fmt.Errorf("await %s get failed: %w", key, err2)
						return
					}
					if result != want {
						errCh <- fmt.Errorf("await %s: got %q, want %q", key, result, want)
					}
				})
			}

			// Wait until every await update is accepted before sending resolveValue updates.
			acceptWG.Wait()

			for i := range numKeys {
				key := fmt.Sprintf("key-%d", i)
				want := tc.value(i)
				doneWG.Go(func() {
					handle, err2 := s.Client.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
						RunID:        w.GetRunID(),
						WorkflowID:   w.GetID(),
						UpdateName:   resolveValueM,
						Args:         []any{key, want},
						WaitForStage: client.WorkflowUpdateStageAccepted,
					})
					if err2 != nil {
						errCh <- fmt.Errorf("resolve %s failed: %w", key, err2)
						return
					}

					var result string
					if err2 = handle.Get(ctx, &result); err2 != nil {
						errCh <- fmt.Errorf("resolve %s get failed: %w", key, err2)
						return
					}
					if result != want {
						errCh <- fmt.Errorf("resolve %s: got %q, want %q", key, result, want)
					}
				})
			}

			doneWG.Wait()
			close(errCh)
			for updateErr := range errCh {
				require.NoError(t, updateErr)
			}

			require.NoError(t, s.Client.SignalWorkflow(ctx, w.GetID(), w.GetRunID(), exitSig, nil))

			var wfResult map[string]any
			require.NoError(t, w.Get(ctx, &wfResult))

			wantMap := make(map[string]any, numKeys)
			for i := range numKeys {
				wantMap[fmt.Sprintf("key-%d", i)] = tc.value(i)
			}
			require.Equal(t, wantMap, wfResult)

			s.AssertContainsEvent(t, w, func(event *history.HistoryEvent) bool {
				return event.EventType == enums.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED
			})
		})
	}
}

package tests

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	configImpl "github.com/roadrunner-server/config/v6"
	"github.com/roadrunner-server/endure/v2"
	"github.com/roadrunner-server/informer/v6"
	"github.com/roadrunner-server/logger/v6"
	"github.com/roadrunner-server/resetter/v6"
	"github.com/roadrunner-server/rpc/v6"
	"github.com/roadrunner-server/server/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rrtemporal "github.com/temporalio/roadrunner-temporal/v6"
	"go.temporal.io/api/enums/v1"
	temporalClient "go.temporal.io/sdk/client"
)

const (
	drainActivitySeconds = 4
	// invocationBudget leaves a 2s polling window before the default 6s shutdown buffer,
	// so shutdown starts while the 4s activity is running and finishes inside the 5s grace period.
	invocationBudget = time.Second * 8
)

// Test_LambdaRuntime verifies that Lambda mode defers polling until an invocation starts,
// reuses PHP pools across invocations, reports invalid budgets, and drains in-flight activities.
func Test_LambdaRuntime(t *testing.T) {
	bootLog := filepath.Join(t.TempDir(), "boots")
	t.Setenv("LAMBDA_BOOT_LOG", bootLog)
	api := startFakeRuntimeAPI(t)

	client, err := temporalClient.Dial(temporalClient.Options{HostPort: "127.0.0.1:7233", Namespace: "default"})
	require.NoError(t, err)
	defer client.Close()

	// Enqueue work before Serve() starts to verify cold start does not poll Temporal.
	preQueuedRun, err := client.ExecuteWorkflow(
		t.Context(),
		temporalClient.StartWorkflowOptions{
			TaskQueue:                "default",
			WorkflowExecutionTimeout: time.Minute,
		},
		"LambdaSlowWorkflow",
		0,
	)
	require.NoError(t, err)

	container := endure.New(slog.LevelError, endure.GracefulShutdownTimeout(time.Minute))

	require.NoError(t, container.RegisterAll(
		&configImpl.Plugin{Timeout: time.Minute, Path: "../configs/.rr-lambda.yaml", Version: "2025.1.11"},
		&rrtemporal.Plugin{},
		&logger.Plugin{},
		&resetter.Plugin{},
		&informer.Plugin{},
		&server.Plugin{},
		&rpc.Plugin{},
	))
	require.NoError(t, container.Init())

	_, err = container.Serve()
	require.NoError(t, err)

	defer func() {
		require.NoError(t, container.Stop())
	}()

	bootsAtStart := phpBoots(t, bootLog)
	require.NotEmpty(t, bootsAtStart, "no PHP worker was started at all")

	t.Run("cold start does not poll before first invocation", func(t *testing.T) {
		time.Sleep(500 * time.Millisecond)
		assert.False(
			t,
			hasEvent(t, client, preQueuedRun, enums.EVENT_TYPE_WORKFLOW_TASK_STARTED),
			"Temporal poller claimed a workflow during Lambda cold-start init",
		)

		res := awaitAnswer(t, api.invoke(t, invocationBudget))
		require.False(t, res.failed, "invocation returned an error: %s", res.body)

		assert.True(
			t,
			hasEvent(t, client, preQueuedRun, enums.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED),
			"pre-queued workflow did not complete during the first invocation",
		)
	})

	t.Run("php pool survives multiple invocations", func(t *testing.T) {
		for range 3 {
			res := awaitAnswer(t, api.invoke(t, invocationBudget))
			require.False(t, res.failed, "invocation returned an error: %s", res.body)
		}

		assert.Equal(
			t,
			bootsAtStart,
			phpBoots(t, bootLog),
			"a PHP worker restarted across invocations",
		)
	})

	t.Run("insufficient budget reports invocation error", func(t *testing.T) {
		res := awaitAnswer(t, api.invoke(t, time.Second*5))
		require.True(t, res.failed, "expected invocation error for budget smaller than shutdown buffer")
		assert.Contains(t, res.body, "insufficient invocation time")
		assert.Equal(t, bootsAtStart, phpBoots(t, bootLog))
	})

	t.Run("running activity drains before invocation response", func(t *testing.T) {
		startedAt := time.Now()
		answered := api.invoke(t, invocationBudget)

		run, err := client.ExecuteWorkflow(
			t.Context(),
			temporalClient.StartWorkflowOptions{
				TaskQueue:                "default",
				WorkflowExecutionTimeout: time.Minute,
			},
			"LambdaSlowWorkflow",
			drainActivitySeconds,
		)
		require.NoError(t, err)

		res := awaitAnswer(t, answered)
		require.False(t, res.failed, "invocation returned an error: %s", res.body)

		elapsed := time.Since(startedAt)
		t.Logf("activity %ds, invocation answered after %s", drainActivitySeconds, elapsed)

		assert.GreaterOrEqual(
			t,
			elapsed,
			time.Second*drainActivitySeconds,
			"invocation answered before the running PHP activity finished",
		)
		assert.Less(
			t,
			elapsed,
			invocationBudget,
			"invocation exceeded the Lambda deadline instead of finishing within the shutdown buffer",
		)
		assert.True(
			t,
			hasEvent(t, client, run, enums.EVENT_TYPE_ACTIVITY_TASK_COMPLETED),
			"activity never completed before invocation shutdown",
		)
	})
}

// phpBoots returns the PID of every PHP worker process started by the pools.
func phpBoots(t *testing.T, bootLog string) []string {
	t.Helper()

	recorded, err := os.ReadFile(bootLog)
	require.NoError(t, err)

	return strings.Fields(string(recorded))
}

func hasEvent(
	t *testing.T,
	client temporalClient.Client,
	run temporalClient.WorkflowRun,
	eventType enums.EventType,
) bool {
	t.Helper()

	iter := client.GetWorkflowHistory(
		t.Context(),
		run.GetID(),
		run.GetRunID(),
		false,
		enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT,
	)

	for iter.HasNext() {
		event, err := iter.Next()
		require.NoError(t, err)

		if event.GetEventType() == eventType {
			return true
		}
	}

	return false
}

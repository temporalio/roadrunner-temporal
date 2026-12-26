package tests

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"tests/helpers"

	"github.com/stretchr/testify/require"
	workerpb "go.temporal.io/api/worker/v1"
	"go.temporal.io/api/workflowservice/v1"
	temporalClient "go.temporal.io/sdk/client"
)

// Test_WorkerHeartbeat_ReportsRunningWorkerAndHostResources verifies that a worker with
// worker_heartbeat_interval sends heartbeats carrying host CPU and memory usage via SysInfoProvider.
func Test_WorkerHeartbeat_ReportsRunningWorkerAndHostResources(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-worker-heartbeat.yaml")

	// Interval is 1s; poll until a heartbeat carrying host memory usage appears.
	require.Eventually(t, func() bool {
		return defaultQueueHeartbeat(t.Context(), s.Client).GetHostInfo().GetCurrentHostMemUsage() > 0
	}, 15*time.Second, time.Second, "server should report a heartbeating worker with host resource usage on the default task queue")

	// Re-fetch outside the Eventually closure to avoid sharing state across goroutines under -race.
	hb := defaultQueueHeartbeat(t.Context(), s.Client)
	require.NotNil(t, hb)

	hi := hb.GetHostInfo()
	require.NotNil(t, hi)

	// SysInfoProvider reports fractions of total capacity in [0, 1].
	require.Greater(t, hi.GetCurrentHostMemUsage(), float32(0))
	require.LessOrEqual(t, hi.GetCurrentHostMemUsage(), float32(1))
	require.GreaterOrEqual(t, hi.GetCurrentHostCpuUsage(), float32(0))
	require.LessOrEqual(t, hi.GetCurrentHostCpuUsage(), float32(1))
}

func defaultQueueHeartbeat(ctx context.Context, c temporalClient.Client) *workerpb.WorkerHeartbeat {
	pid := strconv.Itoa(os.Getpid())

	var newest *workerpb.WorkerListInfo
	var pageToken []byte
	for {
		resp, err := c.WorkflowService().ListWorkers(ctx, &workflowservice.ListWorkersRequest{
			Namespace:     "default",
			PageSize:      100,
			NextPageToken: pageToken,
		})
		if err != nil {
			return nil
		}

		for _, w := range resp.GetWorkers() {
			if w.GetTaskQueue() != "default" || w.GetProcessId() != pid {
				continue
			}
			if newest == nil || w.GetStartTime().AsTime().After(newest.GetStartTime().AsTime()) {
				newest = w
			}
		}

		pageToken = resp.GetNextPageToken()
		if len(pageToken) == 0 {
			break
		}
	}

	if newest == nil {
		return nil
	}

	desc, err := c.WorkflowService().DescribeWorker(ctx, &workflowservice.DescribeWorkerRequest{
		Namespace:         "default",
		WorkerInstanceKey: newest.GetWorkerInstanceKey(),
	})
	if err != nil {
		return nil
	}

	return desc.GetWorkerInfo().GetWorkerHeartbeat()
}

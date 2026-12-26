package tests

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"tests/helpers"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
)

type disasterMode struct {
	name       string
	config     string
	workerFile string
}

var disasterModes = []disasterMode{ //nolint:gochecknoglobals // Shared table for disaster recovery tests.
	{name: "activity", config: "../configs/.rr-proto.yaml", workerFile: "worker.php"},
	{name: "local_activity", config: "../configs/.rr-proto-la.yaml", workerFile: "worker-la.php"},
}

// newTempWorkerConfig creates a temporary PHP wrapper and RoadRunner config in t.TempDir.
// Disaster tests rename the temporary wrapper instead of mutating tracked repository files.
func newTempWorkerConfig(t *testing.T, scriptName string) (cfgPath, wrapperPath string) {
	t.Helper()

	targetScript, err := filepath.Abs(filepath.Join("../php_test_files", scriptName))
	require.NoError(t, err)

	dir := t.TempDir()
	wrapperPath = filepath.Join(dir, scriptName)
	wrapperSrc := fmt.Sprintf("<?php\nrequire %q;\n", targetScript)
	require.NoError(t, os.WriteFile(wrapperPath, []byte(wrapperSrc), 0o600))

	cfgContent := fmt.Sprintf(`version: '3'

rpc:
  listen: tcp://127.0.0.1:6001

server:
  command: "php %s"

temporal:
  address: "127.0.0.1:7233"
  cache_size: 10
  activities:
    num_workers: 4

logs:
  mode: development
  level: debug
`, wrapperPath)

	cfgPath = filepath.Join(dir, ".rr-disaster.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfgContent), 0o600))
	return cfgPath, wrapperPath
}

func Test_WorkerError_DisasterRecovery(t *testing.T) {
	for _, mode := range disasterModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			workers := helpers.GetWorkers(t)
			require.Len(t, workers, 5)

			p, err := os.FindProcess(int(workers[0].Pid))
			require.NoError(t, err)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"TimerWorkflow",
				"Hello World",
			)
			require.NoError(t, err)

			waitForHistoryEvent(t, s.Client, w, enums.EVENT_TYPE_TIMER_STARTED)

			// Kill the workflow worker while the timer runs; the pool must recover cleanly.
			require.NoError(t, p.Kill())

			var result string
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "hello world", result)
		})
	}
}

func Test_ResetAll(t *testing.T) {
	for _, mode := range disasterModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"TimerWorkflow",
				"Hello World",
			)
			require.NoError(t, err)

			var result string
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "hello world", result)

			helpers.ResetWorkers(t)

			w, err = s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"TimerWorkflow",
				"Hello World",
			)
			require.NoError(t, err)

			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "hello world", result)
		})
	}
}

func Test_ResetWFWorker(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	w, err := s.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"TimerWorkflow",
		"Hello World",
	)
	require.NoError(t, err)

	var result string
	require.NoError(t, w.Get(t.Context(), &result))
	assert.Equal(t, "hello world", result)

	wrks := helpers.GetWorkers(t)
	require.Len(t, wrks, 5)

	oldPIDs := make(map[int64]struct{}, len(wrks))
	for i := range wrks {
		oldPIDs[wrks[i].Pid] = struct{}{}
		proc, errF := os.FindProcess(int(wrks[i].Pid))
		require.NoError(t, errF)
		require.NoError(t, proc.Kill())
	}

	// Wait until RoadRunner replaces every killed worker process.
	require.Eventually(t, func() bool {
		current, errW := helpers.TryGetWorkers(t.Context())
		if errW != nil || len(current) != 5 {
			return false
		}
		for i := range current {
			if _, stillOld := oldPIDs[current[i].Pid]; stillOld {
				return false
			}
		}
		return true
	}, 30*time.Second, 200*time.Millisecond)

	w, err = s.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"TimerWorkflow",
		"Hello World",
	)
	require.NoError(t, err)

	require.NoError(t, w.Get(t.Context(), &result))
	assert.Equal(t, "hello world", result)
}

func Test_ActivityError_DisasterRecovery(t *testing.T) {
	for _, mode := range disasterModes {
		t.Run(mode.name, func(t *testing.T) {
			cfgPath, wrapperPath := newTempWorkerConfig(t, mode.workerFile)
			backupPath := wrapperPath + ".bak"

			s := helpers.NewTestServer(t, cfgPath)

			require.NoError(t, os.Rename(wrapperPath, backupPath))
			t.Cleanup(func() {
				_ = os.Rename(backupPath, wrapperPath)
			})

			// Kill all activity workers while the temporary wrapper is missing.
			workers := helpers.GetWorkers(t)
			require.Len(t, workers, 5)

			for i := 1; i < len(workers); i++ {
				p, err := os.FindProcess(int(workers[i].Pid))
				require.NoError(t, err)
				require.NoError(t, p.Kill())
			}

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"SimpleWorkflow",
				"Hello World",
			)
			require.NoError(t, err)

			// Keep the wrapper missing briefly so the pool retries allocation before recovery.
			time.Sleep(750 * time.Millisecond)

			require.NoError(t, os.Rename(backupPath, wrapperPath))

			var result string
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "HELLO WORLD", result)
		})
	}
}

func Test_WorkerError_DisasterRecovery_Heavy(t *testing.T) {
	for _, mode := range disasterModes {
		t.Run(mode.name, func(t *testing.T) {
			cfgPath, wrapperPath := newTempWorkerConfig(t, mode.workerFile)
			backupPath := wrapperPath + ".bak"

			s := helpers.NewTestServer(t, cfgPath)

			require.NoError(t, os.Rename(wrapperPath, backupPath))
			t.Cleanup(func() {
				_ = os.Rename(backupPath, wrapperPath)
			})

			workers := helpers.GetWorkers(t)
			require.Len(t, workers, 5)

			p, err := os.FindProcess(int(workers[0].Pid))
			require.NoError(t, err)
			require.NoError(t, p.Kill())

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"TimerWorkflow",
				"Hello World",
			)
			require.NoError(t, err)

			// Keep the wrapper missing long enough to force multiple workflow pool respawn failures.
			time.Sleep(3 * time.Second)

			require.NoError(t, os.Rename(backupPath, wrapperPath))

			var result string
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "hello world", result)
		})
	}
}

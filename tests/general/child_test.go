package tests

import (
	"testing"
	"tests/helpers"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"
)

type workerMode struct {
	name   string
	config string
	local  bool
}

var regularAndLocalModes = []workerMode{ //nolint:gochecknoglobals // Shared table across general test files.
	{name: "activity", config: "../configs/.rr-proto.yaml", local: false},
	{name: "local_activity", config: "../configs/.rr-proto-la.yaml", local: true},
}

func Test_ExecuteChildWorkflowProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"WithChildWorkflow",
				"Hello World",
			)
			require.NoError(t, err)

			var result string
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "Child: CHILD HELLO WORLD", result)
		})
	}
}

func Test_ExecuteChildStubWorkflowProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"WithChildStubWorkflow",
				"Hello World",
			)
			require.NoError(t, err)

			var result string
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "Child: CHILD HELLO WORLD", result)
		})
	}
}

func Test_ExecuteChildStubWorkflow_02Proto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"ChildStubWorkflow",
				"Hello World",
			)
			require.NoError(t, err)

			var result []string
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, []string{"HELLO WORLD", "UNTYPED"}, result)
		})
	}
}

func Test_SignalChildViaStubWorkflowProto(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	w, err := s.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"SignalChildViaStubWorkflow",
	)
	require.NoError(t, err)

	var result int
	require.NoError(t, w.Get(t.Context(), &result))
	assert.Equal(t, 8, result)
}

package internal

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/worker"
)

func TestWorkerInfoUnmarshalNexusTaskPollerBehavior(t *testing.T) {
	tests := map[string]struct {
		json     string
		expected worker.PollerBehavior
	}{
		"absent": {json: `{}`},
		"null":   {json: `{"NexusTaskPollerBehavior":null}`},
		"simple maximum": {
			json:     `{"NexusTaskPollerBehavior":{"type":"simple_maximum","maximum":7}}`,
			expected: worker.NewPollerBehaviorSimpleMaximum(worker.PollerBehaviorSimpleMaximumOptions{MaximumNumberOfPollers: 7}),
		},
		"autoscaling": {
			json: `{"NexusTaskPollerBehavior":{"type":"autoscaling","minimum":2,"initial":3,"maximum":9}}`,
			expected: worker.NewPollerBehaviorAutoscaling(worker.PollerBehaviorAutoscalingOptions{
				MinimumNumberOfPollers: 2, InitialNumberOfPollers: 3, MaximumNumberOfPollers: 9,
			}),
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var info WorkerInfo
			require.NoError(t, json.Unmarshal([]byte(`{"TaskQueue":"tq","options":`+tt.json+`}`), &info))
			require.Equal(t, WorkerInfo{TaskQueue: "tq", Options: worker.Options{NexusTaskPollerBehavior: tt.expected}}, info)
		})
	}
}

func TestWorkerInfoUnmarshalKeepsOtherFields(t *testing.T) {
	var info WorkerInfo
	require.NoError(t, json.Unmarshal([]byte(`{
		"TaskQueue":"tq",
		"options":{"MaxConcurrentNexusTaskExecutionSize":17,"Identity":"id"},
		"PhpSdkVersion":"2.18.0",
		"Workflows":[{"name":"wf"}],
		"Activities":[{"name":"act"}],
		"NexusServices":[{"name":"svc","operations":["op"]}]
	}`), &info))

	require.Equal(t, WorkerInfo{
		TaskQueue:     "tq",
		Options:       worker.Options{MaxConcurrentNexusTaskExecutionSize: 17, Identity: "id"},
		PhpSdkVersion: "2.18.0",
		Workflows:     []WorkflowInfo{{Name: "wf"}},
		Activities:    []ActivityInfo{{Name: "act"}},
		NexusServices: []NexusServiceInfo{{Name: "svc", Operations: []string{"op"}}},
	}, info)
}

func TestWorkerInfoUnmarshalRejectsUnknownPollerBehavior(t *testing.T) {
	var info WorkerInfo
	err := json.Unmarshal([]byte(`{"options":{"NexusTaskPollerBehavior":{"type":"magic"}}}`), &info)
	require.EqualError(t, err, `unknown poller behavior type "magic"`)
}

package tests

import (
	"context"
	"crypto/rand"
	"crypto/sha512"
	"fmt"
	"strconv"
	"testing"
	"tests/helpers"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/history/v1"
	"go.temporal.io/api/operatorservice/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
)

type User struct {
	Name  string
	Email string
}

func Test_VerifyRegistrationProto(t *testing.T) {
	_ = helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	activities := helpers.GetActivities(t)
	workflows := helpers.GetWorkflows(t)

	assert.Contains(t, workflows, "SimpleWorkflow")
	assert.Contains(t, activities, "SimpleActivity.echo")
	assert.Contains(t, activities, "HeartBeatActivity.doSomething")
	assert.Contains(t, activities, "SimpleActivity.lower")

	nexusServices := helpers.GetNexusServices(t)
	assert.Empty(t, nexusServices)
}

func Test_ExecuteSimpleWorkflow_1Proto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"SimpleWorkflow",
				"Hello World",
			)
			require.NoError(t, err)

			var result string
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "HELLO WORLD", result)
		})
	}
}

func Test_ExecuteSimpleDTOWorkflowProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"SimpleDTOWorkflow",
				User{
					Name:  "Antony",
					Email: "email@world.net",
				},
			)
			require.NoError(t, err)

			var result struct{ Message string }
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "Hello Antony <email@world.net>", result.Message)
		})
	}
}

func Test_ExecuteSimpleWorkflowWithSequenceInBatchProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"WorkflowWithSequence",
				"Hello World",
			)
			require.NoError(t, err)

			var result string
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "OK", result)
		})
	}
}

func Test_MultipleWorkflowsInSingleWorkerProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"SimpleWorkflow",
				"Hello World",
			)
			require.NoError(t, err)

			w2, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"TimerWorkflow",
				"Hello World",
			)
			require.NoError(t, err)

			var result string
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "HELLO WORLD", result)

			require.NoError(t, w2.Get(t.Context(), &result))
			assert.Equal(t, "hello world", result)
		})
	}
}

func Test_ExecuteWorkflowWithParallelScopesProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"ParallelScopesWorkflow",
				"Hello World",
			)
			require.NoError(t, err)

			var result string
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "HELLO WORLD|Hello World|hello world", result)
		})
	}
}

func Test_TimerProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			start := time.Now()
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
			assert.Greater(t, time.Since(start), time.Second)

			s.AssertContainsEvent(t, w, func(event *history.HistoryEvent) bool {
				return event.EventType == enums.EVENT_TYPE_TIMER_STARTED
			})
		})
	}
}

func Test_TimerSummaryProto(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	w, err := s.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"TimerSummaryWorkflow",
		"Hello World",
	)
	require.NoError(t, err)

	var result string
	require.NoError(t, w.Get(t.Context(), &result))
	assert.Equal(t, "hello world", result)

	s.AssertContainsEvent(t, w, func(event *history.HistoryEvent) bool {
		if event.EventType != enums.EVENT_TYPE_TIMER_STARTED {
			return false
		}

		var summary string
		assert.NoError(t, converter.GetDefaultDataConverter().FromPayload(event.GetUserMetadata().GetSummary(), &summary))
		return assert.Equal(t, "rr-timer-summary", summary)
	})
}

func Test_SideEffectProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"SideEffectWorkflow",
				"Hello World",
			)
			require.NoError(t, err)

			var result string
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Contains(t, result, "hello world-")

			s.AssertContainsEvent(t, w, func(event *history.HistoryEvent) bool {
				return event.EventType == enums.EVENT_TYPE_MARKER_RECORDED
			})
		})
	}
}

func Test_EmptyWorkflowProto(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	w, err := s.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"EmptyWorkflow",
		"Hello World",
	)
	require.NoError(t, err)

	var result int
	require.NoError(t, w.Get(t.Context(), &result))
	assert.Equal(t, 42, result)
}

func Test_PromiseChainingProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"ChainedWorkflow",
				"Hello World",
			)
			require.NoError(t, err)

			var result string
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "result:hello world", result)
		})
	}
}

func Test_ActivityHeartbeatProto(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	w, err := s.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"SimpleHeartbeatWorkflow",
		2,
	)
	require.NoError(t, err)

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		we, descErr := s.Client.DescribeWorkflow(t.Context(), w.GetID(), w.GetRunID())
		require.NoError(collect, descErr)
		pending := we.RawResponse.GetPendingActivities()
		require.Len(collect, pending, 1)
		pls := pending[0].GetHeartbeatDetails().GetPayloads()
		require.Len(collect, pls, 1)
		assert.Equal(collect, `{"value":2}`, string(pls[0].GetData()))
	}, 15*time.Second, 100*time.Millisecond)

	var result string
	require.NoError(t, w.Get(t.Context(), &result))
	assert.Equal(t, "OK", result)
}

func Test_ActivityResetProto(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	w, err := s.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"ActivityResetWorkflow",
	)
	require.NoError(t, err)

	// Wait until the activity starts and records its first heartbeat before resetting it.
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		we, descErr := s.Client.DescribeWorkflow(t.Context(), w.GetID(), w.GetRunID())
		require.NoError(collect, descErr)
		pending := we.RawResponse.GetPendingActivities()
		require.Len(collect, pending, 1)
		assert.NotNil(collect, pending[0].GetLastHeartbeatTime())
	}, 15*time.Second, 100*time.Millisecond)

	_, err = s.Client.WorkflowService().ResetActivity(t.Context(), &workflowservice.ResetActivityRequest{
		Namespace: "default",
		Execution: &common.WorkflowExecution{
			WorkflowId: w.GetID(),
			RunId:      w.GetRunID(),
		},
		Activity: &workflowservice.ResetActivityRequest_Type{
			Type: "HeartBeatActivity.untilReset",
		},
	})
	require.NoError(t, err)

	var result string
	require.NoError(t, w.Get(t.Context(), &result))
	assert.Equal(t, `Temporal\Exception\Client\ActivityResetException`, result)
}

func Test_BinaryPayloadProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			rnd := make([]byte, 2500)
			_, err := rand.Read(rnd)
			require.NoError(t, err)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"BinaryWorkflow",
				rnd,
			)
			require.NoError(t, err)

			var result string
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, fmt.Sprintf("%x", sha512.Sum512(rnd)), result)
		})
	}
}

func Test_ContinueAsNewProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"ContinuableWorkflow",
				1,
			)
			require.NoError(t, err)

			require.EventuallyWithT(t, func(collect *assert.CollectT) {
				we, descErr := s.Client.DescribeWorkflow(t.Context(), w.GetID(), w.GetRunID())
				require.NoError(collect, descErr)
				assert.Equal(collect, enums.WORKFLOW_EXECUTION_STATUS_CONTINUED_AS_NEW, we.Status)
			}, 15*time.Second, 100*time.Millisecond)

			var result string
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "OK6", result)
		})
	}
}

func Test_ActivityStubWorkflowProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"ActivityStubWorkflow",
				"hello world",
			)
			require.NoError(t, err)

			var result []string
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, []string{
				"HELLO WORLD",
				"invalid method call",
				"UNTYPED",
			}, result)
		})
	}
}

func Test_ExecuteProtoWorkflowProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"ProtoPayloadWorkflow",
			)
			require.NoError(t, err)

			var result common.WorkflowExecution
			require.NoError(t, w.Get(t.Context(), &result))
			assert.Equal(t, "updated", result.RunId)
			assert.Equal(t, "workflow id", result.WorkflowId)
		})
	}
}

func Test_SagaWorkflowProto(t *testing.T) {
	for _, mode := range regularAndLocalModes {
		t.Run(mode.name, func(t *testing.T) {
			s := helpers.NewTestServer(t, mode.config)

			w, err := s.Client.ExecuteWorkflow(
				t.Context(),
				client.StartWorkflowOptions{TaskQueue: "default"},
				"SagaWorkflow",
			)
			require.NoError(t, err)

			var result string
			err = w.Get(t.Context(), &result)
			require.ErrorContains(t, err, "failed activity")

			// Verify both registered saga compensation actions executed before the workflow failed.
			outputs := collectActivityResults(t, s.Client, w, mode.local)
			assert.Contains(t, outputs, "COMPENSATE ECHO")
			assert.Contains(t, outputs, "compensate lower")
		})
	}
}

func collectActivityResults(t *testing.T, c client.Client, w client.WorkflowRun, local bool) []string {
	t.Helper()

	dc := converter.GetDefaultDataConverter()
	iter := c.GetWorkflowHistory(
		t.Context(),
		w.GetID(),
		w.GetRunID(),
		false,
		enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT,
	)

	var results []string
	for iter.HasNext() {
		ev, err := iter.Next()
		require.NoError(t, err)

		var pls *common.Payloads
		if local {
			attrs := ev.GetMarkerRecordedEventAttributes()
			if attrs == nil || attrs.GetMarkerName() != "LocalActivity" {
				continue
			}
			pls = attrs.GetDetails()["result"]
		} else {
			attrs := ev.GetActivityTaskCompletedEventAttributes()
			if attrs == nil {
				continue
			}
			pls = attrs.GetResult()
		}

		if len(pls.GetPayloads()) == 0 {
			continue
		}
		var val string
		if err := dc.FromPayloads(pls, &val); err == nil {
			results = append(results, val)
		}
	}

	return results
}

func Test_UpsertSearchAttributesWorkflowProto(t *testing.T) {
	s := helpers.NewTestServer(t, "../configs/.rr-proto.yaml")

	_, err := s.Client.OperatorService().AddSearchAttributes(t.Context(), &operatorservice.AddSearchAttributesRequest{
		SearchAttributes: map[string]enums.IndexedValueType{
			"attr1": enums.INDEXED_VALUE_TYPE_KEYWORD,
			"attr2": enums.INDEXED_VALUE_TYPE_BOOL,
		},
		Namespace: "default",
	})
	require.NoError(t, err)

	w, err := s.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"UpsertSearchAttributesWorkflow",
	)
	require.NoError(t, err)

	var result string
	ctx2, cancel2 := context.WithTimeout(t.Context(), time.Minute)
	defer cancel2()
	require.NoError(t, w.Get(ctx2, &result))
	require.Equal(t, "done", result)

	ctx3, cancel3 := context.WithTimeout(t.Context(), time.Minute)
	defer cancel3()
	we, err := s.Client.DescribeWorkflow(ctx3, w.GetID(), w.GetRunID())
	require.NoError(t, err)

	searchAttributes := we.RawResponse.GetWorkflowExecutionInfo().GetSearchAttributes().GetIndexedFields()
	require.Equal(t, `"attr1-value"`, string(searchAttributes["attr1"].GetData()))

	attr2, err := strconv.ParseBool(string(searchAttributes["attr2"].GetData()))
	require.NoError(t, err)
	require.True(t, attr2)
}

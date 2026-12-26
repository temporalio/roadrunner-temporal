package tests

import (
	"testing"
	"tests/helpers"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
)

func Test_CustomDataConverter(t *testing.T) {
	customDC := &helpers.TestDataConverterPlugin{}
	unlistedDC := &helpers.UnlistedDataConverterPlugin{}

	s := helpers.NewTestServerWithPlugins(t, "../configs/.rr-data-converter.yaml", customDC, unlistedDC)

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

	we, err := s.Client.DescribeWorkflow(t.Context(), w.GetID(), w.GetRunID())
	require.NoError(t, err)
	assert.Equal(t, enums.WORKFLOW_EXECUTION_STATUS_COMPLETED, we.Status)

	// Verify the worker encoded the timer summary metadata with the configured custom converter.
	s.AssertContainsEvent(t, w, func(event *history.HistoryEvent) bool {
		if event.EventType != enums.EVENT_TYPE_TIMER_STARTED {
			return false
		}

		summaryPayload := event.GetUserMetadata().GetSummary()
		require.NotNil(t, summaryPayload)
		assert.Equal(t, helpers.CustomDataConverterEncoding, string(summaryPayload.GetMetadata()["encoding"]))

		var summary string
		require.NoError(t, customDC.FromPayload(summaryPayload, &summary))
		assert.Equal(t, "rr-timer-summary", summary)
		return true
	})

	assert.Positive(t, customDC.ToPayloadCalls(), "expected configured custom data converter to encode payloads")
	assert.Zero(t, unlistedDC.ToPayloadCalls(), "expected unlisted data converter to be excluded by data_converters config")
}

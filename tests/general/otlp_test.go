package tests

import (
	"testing"
	"tests/helpers"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
)

func Test_OtlpInterceptor(t *testing.T) {
	s, otelInterceptor := helpers.NewTestServerWithOtelInterceptor(t)

	w, err := s.Client.ExecuteWorkflow(
		t.Context(),
		client.StartWorkflowOptions{TaskQueue: "default"},
		"SimpleWorkflow",
		"test-input",
	)
	require.NoError(t, err)

	var result string
	require.NoError(t, w.Get(t.Context(), &result))
	assert.Equal(t, "TEST-INPUT", result)

	we, err := s.Client.DescribeWorkflow(t.Context(), w.GetID(), w.GetRunID())
	require.NoError(t, err)
	assert.Equal(t, enums.WORKFLOW_EXECUTION_STATUS_COMPLETED, we.Status)

	s.Stop()

	spans := otelInterceptor.Exp.GetSpans()
	require.NotEmpty(t, spans, "expected OTEL spans to be captured")
	require.Contains(t, spanNames(spans), "RunActivity:SimpleActivity.echo")
}

func spanNames(spans tracetest.SpanStubs) []string {
	names := make([]string, len(spans))
	for i, s := range spans {
		names[i] = s.Name
	}
	return names
}

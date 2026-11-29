package aggregatedpool

import (
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/temporalio/roadrunner-temporal/v6/api"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	sdkinterceptor "go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// mockPayloadConverter implements converter.PayloadConverter for testing.
type mockPayloadConverter struct {
	encoding string
}

func (m *mockPayloadConverter) ToPayload(any) (*commonpb.Payload, error) { return nil, nil }
func (m *mockPayloadConverter) FromPayload(*commonpb.Payload, any) error { return nil }
func (m *mockPayloadConverter) ToString(*commonpb.Payload) string        { return "" }
func (m *mockPayloadConverter) Encoding() string                         { return m.encoding }

// mockInterceptor is a minimal api.Interceptor for testing.
type mockInterceptor struct {
	name string
	wi   sdkinterceptor.WorkerInterceptor
}

func (m *mockInterceptor) Name() string                                        { return m.name }
func (m *mockInterceptor) WorkerInterceptor() sdkinterceptor.WorkerInterceptor { return m.wi }

// taggedWorkerInterceptor embeds the base and carries a tag so we can identify it.
type taggedWorkerInterceptor struct {
	sdkinterceptor.WorkerInterceptorBase
	tag string
}

func newMock(name string) (*mockInterceptor, *taggedWorkerInterceptor) {
	wi := &taggedWorkerInterceptor{tag: name}
	return &mockInterceptor{name: name, wi: wi}, wi
}

func TestResolveInterceptors_EmptyConfig_ReturnsAll(t *testing.T) {
	mockA, wiA := newMock("a")
	mockB, wiB := newMock("b")

	interceptors := map[string]api.Interceptor{
		"a": mockA,
		"b": mockB,
	}

	result, err := ResolveInterceptors(interceptors, nil)
	require.NoError(t, err)

	// first element is always the built-in interceptor
	assert.Len(t, result, 3)

	// collect tags from non-builtin interceptors (positions 1+)
	tags := make(map[string]bool, 2)
	for _, wi := range result[1:] {
		tagged, ok := wi.(*taggedWorkerInterceptor)
		require.True(t, ok)
		tags[tagged.tag] = true
	}

	assert.True(t, tags[wiA.tag])
	assert.True(t, tags[wiB.tag])
}

func TestResolveInterceptors_EnabledSubset(t *testing.T) {
	mockA, wiA := newMock("a")
	mockB, wiB := newMock("b")
	mockC, wiC := newMock("c")

	interceptors := map[string]api.Interceptor{
		"a": mockA,
		"b": mockB,
		"c": mockC,
	}

	result, err := ResolveInterceptors(interceptors, []string{"c", "a", "b"})
	require.NoError(t, err)
	require.Len(t, result, 4) // built-in + 3

	// verify exact order after the built-in
	assert.Equal(t, wiC, result[1])
	assert.Equal(t, wiA, result[2])
	assert.Equal(t, wiB, result[3])
}

func TestResolveInterceptors_EnabledSubset_FiltersUnlisted(t *testing.T) {
	mockA, wiA := newMock("a")
	mockB, _ := newMock("b")
	mockC, wiC := newMock("c")

	interceptors := map[string]api.Interceptor{
		"a": mockA,
		"b": mockB,
		"c": mockC,
	}

	// register a, b, c — enable only a, c → only a, c returned
	result, err := ResolveInterceptors(interceptors, []string{"a", "c"})
	require.NoError(t, err)
	require.Len(t, result, 3) // built-in + 2

	assert.Equal(t, wiA, result[1])
	assert.Equal(t, wiC, result[2])
}

func TestResolveInterceptors_UnknownName_ReturnsError(t *testing.T) {
	mockA, _ := newMock("a")

	interceptors := map[string]api.Interceptor{
		"a": mockA,
	}

	_, err := ResolveInterceptors(interceptors, []string{"a", "nonexistent"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"nonexistent"`)
}

func TestResolveInterceptors_NilMap_NilConfig(t *testing.T) {
	result, err := ResolveInterceptors(nil, nil)
	require.NoError(t, err)

	// only the built-in interceptor
	assert.Len(t, result, 1)
}

func TestResolveInterceptors_NilMap_WithConfig(t *testing.T) {
	_, err := ResolveInterceptors(nil, []string{"a"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"a"`)
}

func TestResolveInterceptors_DuplicateNames(t *testing.T) {
	mockA, _ := newMock("a")

	interceptors := map[string]api.Interceptor{
		"a": mockA,
	}

	result, err := ResolveInterceptors(interceptors, []string{"a", "a"})
	require.NoError(t, err)

	// built-in + 2 copies of "a"
	assert.Len(t, result, 3)
}

func TestResolveDataConverters_EmptyConfig_ReturnsAll(t *testing.T) {
	dcA := &mockPayloadConverter{encoding: "encoding/a"}
	dcB := &mockPayloadConverter{encoding: "encoding/b"}

	converters := map[string]converter.PayloadConverter{
		"encoding/a": dcA,
		"encoding/b": dcB,
	}

	result, err := ResolveDataConverters(converters, nil)
	require.NoError(t, err)
	assert.Len(t, result, 2)

	encodings := make(map[string]bool, 2)
	for _, dc := range result {
		encodings[dc.Encoding()] = true
	}
	assert.True(t, encodings["encoding/a"])
	assert.True(t, encodings["encoding/b"])
}

func TestResolveDataConverters_EnabledSubset(t *testing.T) {
	dcA := &mockPayloadConverter{encoding: "encoding/a"}
	dcB := &mockPayloadConverter{encoding: "encoding/b"}
	dcC := &mockPayloadConverter{encoding: "encoding/c"}

	converters := map[string]converter.PayloadConverter{
		"encoding/a": dcA,
		"encoding/b": dcB,
		"encoding/c": dcC,
	}

	result, err := ResolveDataConverters(converters, []string{"encoding/c", "encoding/a", "encoding/b"})
	require.NoError(t, err)
	require.Len(t, result, 3)

	assert.Equal(t, dcC, result[0])
	assert.Equal(t, dcA, result[1])
	assert.Equal(t, dcB, result[2])
}

func TestResolveDataConverters_EnabledSubset_FiltersUnlisted(t *testing.T) {
	dcA := &mockPayloadConverter{encoding: "encoding/a"}
	dcB := &mockPayloadConverter{encoding: "encoding/b"}
	dcC := &mockPayloadConverter{encoding: "encoding/c"}

	converters := map[string]converter.PayloadConverter{
		"encoding/a": dcA,
		"encoding/b": dcB,
		"encoding/c": dcC,
	}

	// register a, b, c — enable only a, c → only a, c returned
	result, err := ResolveDataConverters(converters, []string{"encoding/a", "encoding/c"})
	require.NoError(t, err)
	require.Len(t, result, 2)

	assert.Equal(t, dcA, result[0])
	assert.Equal(t, dcC, result[1])
}

func TestResolveDataConverters_UnknownEncoding_ReturnsError(t *testing.T) {
	dcA := &mockPayloadConverter{encoding: "encoding/a"}

	converters := map[string]converter.PayloadConverter{
		"encoding/a": dcA,
	}

	_, err := ResolveDataConverters(converters, []string{"encoding/a", "encoding/nonexistent"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"encoding/nonexistent"`)
}

func TestResolveDataConverters_NilMap_NilConfig(t *testing.T) {
	result, err := ResolveDataConverters(nil, nil)
	require.NoError(t, err)
	assert.Nil(t, result)
}

func TestResolveDataConverters_NilMap_WithConfig(t *testing.T) {
	_, err := ResolveDataConverters(nil, []string{"encoding/a"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"encoding/a"`)
}

func TestRegisterWorkflow_NoPanic_OK(t *testing.T) {
	require.NoError(t, registerWorkflow(func() {}, "Foo", "my-task-queue"))
}

func TestRegisterWorkflow_VersioningPanic_FriendlyError(t *testing.T) {
	err := registerWorkflow(func() {
		panic("workflow type does not have a versioning behavior")
	}, "Foo", "my-task-queue")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "Foo", "should name the offending workflow")
	assert.Contains(t, err.Error(), "my-task-queue", "should name the task queue")
	assert.Contains(t, err.Error(), "versioning behavior")
}

func TestRegisterWorkflow_OtherStringPanic_GenericErrorKeepsCause(t *testing.T) {
	err := registerWorkflow(func() { panic("boom") }, "Foo", "my-task-queue")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "Foo")
	assert.Contains(t, err.Error(), "boom", "should preserve the original panic value")
}

func TestRegisterWorkflow_NonStringPanic_Handled(t *testing.T) {
	err := registerWorkflow(func() { panic(42) }, "Foo", "my-task-queue")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "42", "should preserve a non-string panic value")
}

func TestCreateNexusService_InvalidOperations(t *testing.T) {
	h := &NexusHandler{}

	cases := []struct {
		name       string
		operations []string
		wantErr    string
	}{
		{
			name:       "duplicate operation name",
			operations: []string{"charge", "charge"},
			wantErr:    "duplicate operations: charge",
		},
		{
			name:       "empty operation name",
			operations: []string{""},
			wantErr:    "no name",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := h.CreateNexusService("my-task-queue", "billing", tc.operations)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "billing")
			assert.Contains(t, err.Error(), "my-task-queue")
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestTemporalWorkers_DuplicateNexusService_ReturnsError(t *testing.T) {
	temporalClient, err := client.NewLazyClient(client.Options{})
	require.NoError(t, err)
	t.Cleanup(temporalClient.Close)

	log := slog.New(slog.DiscardHandler)
	actDef := NewActivityDefinition(nil, nil, log, false)
	nexusHandler := NewNexusHandler(nil, nil, log, "default")

	workers := []*internal.WorkerInfo{{
		TaskQueue: "nexus-tq",
		NexusServices: []internal.NexusServiceInfo{
			{Name: "billing", Operations: []string{"charge"}},
			{Name: "billing", Operations: []string{"refund"}},
		},
	}}

	_, err = TemporalWorkers(nil, actDef, nexusHandler, workers, log, temporalClient, nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "billing")
	assert.Contains(t, err.Error(), "nexus-tq")
}

func TestTemporalWorkers_MultipleDynamicWorkflows_ReturnsError(t *testing.T) {
	temporalClient, err := client.NewLazyClient(client.Options{})
	require.NoError(t, err)
	t.Cleanup(temporalClient.Close)

	workers := []*internal.WorkerInfo{{
		TaskQueue: "default",
		Workflows: []internal.WorkflowInfo{
			{Name: "DynamicOne", Dynamic: true},
			{Name: "DynamicTwo", Dynamic: true},
		},
	}}

	_, err = TemporalWorkers(nil, nil, nil, workers, slog.New(slog.DiscardHandler), temporalClient, nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "multiple dynamic workflows")
	assert.Contains(t, err.Error(), "default")
}

func TestTemporalWorkers_DynamicWorkflowVersioning(t *testing.T) {
	version := worker.WorkerDeploymentVersion{DeploymentName: "foo", BuildID: "baz"}

	cases := []struct {
		name           string
		deploymentOpts worker.DeploymentOptions
		behavior       workflow.VersioningBehavior
		wantErr        string
		wantCallback   bool
		wantBehavior   workflow.VersioningBehavior
	}{
		{
			name: "pinned behavior with versioning enabled",
			deploymentOpts: worker.DeploymentOptions{
				UseVersioning: true,
				Version:       version,
			},
			behavior:     workflow.VersioningBehaviorPinned,
			wantCallback: true,
			wantBehavior: workflow.VersioningBehaviorPinned,
		},
		{
			name: "auto-upgrade behavior with versioning enabled",
			deploymentOpts: worker.DeploymentOptions{
				UseVersioning: true,
				Version:       version,
			},
			behavior:     workflow.VersioningBehaviorAutoUpgrade,
			wantCallback: true,
			wantBehavior: workflow.VersioningBehaviorAutoUpgrade,
		},
		{
			name: "pinned behavior overrides worker default",
			deploymentOpts: worker.DeploymentOptions{
				UseVersioning:             true,
				Version:                   version,
				DefaultVersioningBehavior: workflow.VersioningBehaviorAutoUpgrade,
			},
			behavior:     workflow.VersioningBehaviorPinned,
			wantCallback: true,
			wantBehavior: workflow.VersioningBehaviorPinned,
		},
		{
			name: "unspecified behavior uses worker default",
			deploymentOpts: worker.DeploymentOptions{
				UseVersioning:             true,
				Version:                   version,
				DefaultVersioningBehavior: workflow.VersioningBehaviorAutoUpgrade,
			},
			behavior:     workflow.VersioningBehaviorUnspecified,
			wantCallback: false,
		},
		{
			name: "unspecified behavior without worker default returns error",
			deploymentOpts: worker.DeploymentOptions{
				UseVersioning: true,
				Version:       version,
			},
			behavior: workflow.VersioningBehaviorUnspecified,
			wantErr:  `temporal_register_workflow: workflow "Dynamic" on task queue "default" has no versioning behavior set while worker versioning is enabled; set a VersioningBehavior on the workflow or a DefaultVersioningBehavior on the worker`,
		},
		{
			name: "unspecified behavior with versioning disabled",
			deploymentOpts: worker.DeploymentOptions{
				UseVersioning: false,
			},
			behavior:     workflow.VersioningBehaviorUnspecified,
			wantCallback: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			temporalClient, err := client.NewLazyClient(client.Options{})
			require.NoError(t, err)
			t.Cleanup(temporalClient.Close)

			var registered bool
			var gotOpts workflow.DynamicRegisterOptions

			capturePlugin, err := temporal.NewSimplePlugin(temporal.SimplePluginOptions{
				Name: "test-capture-dynamic-workflow",
				ConfigureWorker: func(_ context.Context, opts worker.PluginConfigureWorkerOptions) error {
					opts.WorkerRegistryOptions.OnRegisterDynamicWorkflow = func(_ any, regOpts workflow.DynamicRegisterOptions) {
						registered = true
						gotOpts = regOpts
					}
					return nil
				},
			})
			require.NoError(t, err)

			workers := []*internal.WorkerInfo{{
				TaskQueue: "default",
				Options: worker.Options{
					DeploymentOptions: tc.deploymentOpts,
					Plugins:           []worker.Plugin{capturePlugin},
				},
				Workflows: []internal.WorkflowInfo{
					{Name: "Dynamic", Dynamic: true, VersioningBehavior: tc.behavior},
				},
			}}

			_, err = TemporalWorkers(nil, &Activity{disableActivityWorkers: true}, nil, workers, slog.New(slog.DiscardHandler), temporalClient, nil, nil)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.False(t, registered)
				return
			}

			require.NoError(t, err)
			require.True(t, registered)

			if !tc.wantCallback {
				assert.Nil(t, gotOpts.LoadDynamicRuntimeOptions)
				return
			}

			require.NotNil(t, gotOpts.LoadDynamicRuntimeOptions)
			runtimeOpts, err := gotOpts.LoadDynamicRuntimeOptions(workflow.LoadDynamicRuntimeOptionsDetails{
				WorkflowType: workflow.Type{Name: "AnyDynamicWorkflow"},
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantBehavior, runtimeOpts.VersioningBehavior)
		})
	}
}

func TestResolveDataConverters_DuplicateEncodings(t *testing.T) {
	dcA := &mockPayloadConverter{encoding: "encoding/a"}

	converters := map[string]converter.PayloadConverter{
		"encoding/a": dcA,
	}

	result, err := ResolveDataConverters(converters, []string{"encoding/a", "encoding/a"})
	require.NoError(t, err)
	assert.Len(t, result, 2)
}

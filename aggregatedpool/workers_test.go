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

// taggedWorkerInterceptor embeds the base and carries a tag so tests can verify ordering.
type taggedWorkerInterceptor struct {
	sdkinterceptor.WorkerInterceptorBase
	tag string
}

func newMock(name string) (*mockInterceptor, *taggedWorkerInterceptor) {
	wi := &taggedWorkerInterceptor{tag: name}
	return &mockInterceptor{name: name, wi: wi}, wi
}

func TestResolveInterceptors(t *testing.T) {
	mockA, wiA := newMock("a")
	mockB, wiB := newMock("b")
	mockC, wiC := newMock("c")
	all := map[string]api.Interceptor{"c": mockC, "a": mockA, "b": mockB}

	cases := []struct {
		name         string
		interceptors map[string]api.Interceptor
		enabledOrder []string
		wantOrder    []sdkinterceptor.WorkerInterceptor
		wantErr      string
	}{
		{
			name:         "empty config returns all in sorted order with built-in last",
			interceptors: all,
			wantOrder:    []sdkinterceptor.WorkerInterceptor{wiA, wiB, wiC},
		},
		{
			name:         "enabled order preserves explicit order with built-in last",
			interceptors: all,
			enabledOrder: []string{"c", "a", "b"},
			wantOrder:    []sdkinterceptor.WorkerInterceptor{wiC, wiA, wiB},
		},
		{
			name:         "enabled subset filters unlisted",
			interceptors: all,
			enabledOrder: []string{"a", "c"},
			wantOrder:    []sdkinterceptor.WorkerInterceptor{wiA, wiC},
		},
		{
			name:         "duplicate names repeat interceptor",
			interceptors: map[string]api.Interceptor{"a": mockA},
			enabledOrder: []string{"a", "a"},
			wantOrder:    []sdkinterceptor.WorkerInterceptor{wiA, wiA},
		},
		{
			name:         "nil map and nil config returns only built-in",
			interceptors: nil,
			wantOrder:    nil,
		},
		{
			name:         "unknown name returns error",
			interceptors: map[string]api.Interceptor{"a": mockA},
			enabledOrder: []string{"a", "nonexistent"},
			wantErr:      `"nonexistent"`,
		},
		{
			name:         "nil map with config returns error",
			interceptors: nil,
			enabledOrder: []string{"a"},
			wantErr:      `"a"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for range 10 {
				result, err := ResolveInterceptors(tc.interceptors, tc.enabledOrder)
				if tc.wantErr != "" {
					require.Error(t, err)
					assert.Contains(t, err.Error(), tc.wantErr)
					return
				}

				require.NoError(t, err)
				require.Len(t, result, len(tc.wantOrder)+1)
				for i, want := range tc.wantOrder {
					assert.Equal(t, want, result[i])
				}
				_, isBuiltin := result[len(result)-1].(*workerInterceptor)
				assert.True(t, isBuiltin, "built-in workerInterceptor must be last")
			}
		})
	}
}

func TestResolveDataConverters(t *testing.T) {
	dcA := &mockPayloadConverter{encoding: "encoding/a"}
	dcB := &mockPayloadConverter{encoding: "encoding/b"}
	dcC := &mockPayloadConverter{encoding: "encoding/c"}
	all := map[string]converter.PayloadConverter{
		"encoding/c": dcC,
		"encoding/a": dcA,
		"encoding/b": dcB,
	}

	cases := []struct {
		name         string
		converters   map[string]converter.PayloadConverter
		enabledOrder []string
		want         []converter.PayloadConverter
		wantErr      string
	}{
		{
			name:       "empty config returns all in sorted encoding order",
			converters: all,
			want:       []converter.PayloadConverter{dcA, dcB, dcC},
		},
		{
			name:         "enabled order preserves explicit order",
			converters:   all,
			enabledOrder: []string{"encoding/c", "encoding/a", "encoding/b"},
			want:         []converter.PayloadConverter{dcC, dcA, dcB},
		},
		{
			name:         "enabled subset filters unlisted",
			converters:   all,
			enabledOrder: []string{"encoding/a", "encoding/c"},
			want:         []converter.PayloadConverter{dcA, dcC},
		},
		{
			name:         "duplicate encodings repeat converter",
			converters:   map[string]converter.PayloadConverter{"encoding/a": dcA},
			enabledOrder: []string{"encoding/a", "encoding/a"},
			want:         []converter.PayloadConverter{dcA, dcA},
		},
		{
			name:       "nil map and nil config returns nil",
			converters: nil,
			want:       nil,
		},
		{
			name:         "unknown encoding returns error",
			converters:   map[string]converter.PayloadConverter{"encoding/a": dcA},
			enabledOrder: []string{"encoding/a", "encoding/nonexistent"},
			wantErr:      `"encoding/nonexistent"`,
		},
		{
			name:         "nil map with config returns error",
			converters:   nil,
			enabledOrder: []string{"encoding/a"},
			wantErr:      `"encoding/a"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for range 10 {
				result, err := ResolveDataConverters(tc.converters, tc.enabledOrder)
				if tc.wantErr != "" {
					require.Error(t, err)
					assert.Contains(t, err.Error(), tc.wantErr)
					return
				}

				require.NoError(t, err)
				assert.Equal(t, tc.want, result)
			}
		})
	}
}

func TestRegisterWorkflow(t *testing.T) {
	cases := []struct {
		name      string
		fn        func()
		wantParts []string
	}{
		{
			name: "no panic succeeds",
			fn:   func() {},
		},
		{
			name:      "versioning panic returns friendly hint",
			fn:        func() { panic("workflow type does not have a versioning behavior") },
			wantParts: []string{"Foo", "my-task-queue", "versioning behavior"},
		},
		{
			name:      "other string panic keeps cause",
			fn:        func() { panic("boom") },
			wantParts: []string{"Foo", "boom"},
		},
		{
			name:      "non-string panic keeps value",
			fn:        func() { panic(42) },
			wantParts: []string{"42"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := registerWorkflow(tc.fn, "Foo", "my-task-queue")
			if len(tc.wantParts) == 0 {
				require.NoError(t, err)
				return
			}

			require.Error(t, err)
			for _, part := range tc.wantParts {
				assert.Contains(t, err.Error(), part)
			}
		})
	}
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

func TestTemporalWorkers_RegistrationErrors(t *testing.T) {
	cases := []struct {
		name      string
		workers   []*internal.WorkerInfo
		wantParts []string
	}{
		{
			name: "duplicate nexus service",
			workers: []*internal.WorkerInfo{{
				TaskQueue: "nexus-tq",
				NexusServices: []internal.NexusServiceInfo{
					{Name: "billing", Operations: []string{"charge"}},
					{Name: "billing", Operations: []string{"refund"}},
				},
			}},
			wantParts: []string{"billing", "nexus-tq"},
		},
		{
			name: "multiple dynamic workflows",
			workers: []*internal.WorkerInfo{{
				TaskQueue: "default",
				Workflows: []internal.WorkflowInfo{
					{Name: "DynamicOne", Dynamic: true},
					{Name: "DynamicTwo", Dynamic: true},
				},
			}},
			wantParts: []string{"multiple dynamic workflows", "default"},
		},
		{
			name: "duplicate activity name",
			workers: []*internal.WorkerInfo{{
				TaskQueue: "act-tq",
				Activities: []internal.ActivityInfo{
					{Name: "DuplicateAct"},
					{Name: "DuplicateAct"},
				},
			}},
			wantParts: []string{"DuplicateAct", "act-tq"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			temporalClient, err := client.NewLazyClient(client.Options{})
			require.NoError(t, err)
			t.Cleanup(temporalClient.Close)

			log := slog.New(slog.DiscardHandler)
			actDef := NewActivityDefinition(nil, nil, log, false)
			nexusHandler := NewNexusHandler(nil, nil, log, "default")

			_, err = TemporalWorkers(nil, actDef, nexusHandler, tc.workers, log, temporalClient, nil, nil)
			require.Error(t, err)
			for _, part := range tc.wantParts {
				assert.Contains(t, err.Error(), part)
			}
		})
	}
}

func TestTemporalWorkers_DoesNotMutateWorkerInfo(t *testing.T) {
	temporalClient, err := client.NewLazyClient(client.Options{})
	require.NoError(t, err)
	t.Cleanup(temporalClient.Close)

	log := slog.New(slog.DiscardHandler)
	actDef := NewActivityDefinition(nil, nil, log, true)
	orig := &internal.WorkerInfo{}

	_, err = TemporalWorkers(nil, actDef, nil, []*internal.WorkerInfo{orig}, log, temporalClient, nil, nil)
	require.NoError(t, err)

	assert.Empty(t, orig.TaskQueue, "TemporalWorkers must not mutate WorkerInfo.TaskQueue")
	assert.Empty(t, orig.Options.Identity, "TemporalWorkers must not mutate WorkerInfo.Options.Identity")
	assert.Empty(t, orig.Options.Interceptors, "TemporalWorkers must not mutate WorkerInfo.Options.Interceptors")
	assert.Nil(t, orig.Options.SysInfoProvider, "TemporalWorkers must not mutate WorkerInfo.Options.SysInfoProvider")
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

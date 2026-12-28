package internal

import (
	jsonv1 "encoding/json"
	"fmt"

	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// WorkerInfo lists available task queues, workflows, activities, and Nexus services.
type WorkerInfo struct {
	// TaskQueue is the task queue assigned to the worker.
	TaskQueue string `json:"TaskQueue"`
	// Options holds worker configuration options.
	Options worker.Options `json:"options"`
	// PhpSdkVersion is the PHP SDK version.
	PhpSdkVersion string `json:"PhpSdkVersion,omitempty"`
	// Flags holds internal worker flags.
	Flags map[string]string `json:"Flags,omitempty"`
	// Workflows lists workflows provided by the worker.
	Workflows []WorkflowInfo
	// Activities lists activities provided by the worker.
	Activities []ActivityInfo
	// NexusServices lists Nexus services provided by the worker.
	NexusServices []NexusServiceInfo `json:"NexusServices,omitempty"`
}

// UnmarshalJSON decodes WorkerInfo and maps PHP poller behavior objects to Temporal SDK implementations.
func (w *WorkerInfo) UnmarshalJSON(data []byte) error {
	type workerInfoAlias WorkerInfo
	var wire struct {
		workerInfoAlias
		Options *workerOptionsWire `json:"options"`
	}

	if err := jsonv1.Unmarshal(data, &wire); err != nil {
		return err
	}

	*w = WorkerInfo(wire.workerInfoAlias)
	if wire.Options == nil {
		return nil
	}

	opts, err := wire.Options.toWorkerOptions()
	if err != nil {
		return err
	}
	w.Options = opts

	return nil
}

type workerOptionsWire struct {
	worker.Options
	WorkflowTaskPollerBehavior *pollerBehaviorWire `json:"WorkflowTaskPollerBehavior"`
	ActivityTaskPollerBehavior *pollerBehaviorWire `json:"ActivityTaskPollerBehavior"`
	NexusTaskPollerBehavior    *pollerBehaviorWire `json:"NexusTaskPollerBehavior"`
}

func (o *workerOptionsWire) toWorkerOptions() (worker.Options, error) {
	opts := o.Options

	wfBehavior, err := o.WorkflowTaskPollerBehavior.toPollerBehavior()
	if err != nil {
		return worker.Options{}, fmt.Errorf("workflow task poller behavior: %w", err)
	}
	opts.WorkflowTaskPollerBehavior = wfBehavior

	actBehavior, err := o.ActivityTaskPollerBehavior.toPollerBehavior()
	if err != nil {
		return worker.Options{}, fmt.Errorf("activity task poller behavior: %w", err)
	}
	opts.ActivityTaskPollerBehavior = actBehavior

	nexusBehavior, err := o.NexusTaskPollerBehavior.toPollerBehavior()
	if err != nil {
		return worker.Options{}, fmt.Errorf("nexus task poller behavior: %w", err)
	}
	opts.NexusTaskPollerBehavior = nexusBehavior

	return opts, nil
}

type pollerBehaviorWire struct {
	Type    string `json:"type"`
	Maximum int    `json:"maximum"`
	Minimum int    `json:"minimum"`
	Initial int    `json:"initial"`
}

func (p *pollerBehaviorWire) toPollerBehavior() (worker.PollerBehavior, error) {
	if p == nil {
		return nil, nil
	}

	switch p.Type {
	case "simple_maximum":
		return worker.NewPollerBehaviorSimpleMaximum(worker.PollerBehaviorSimpleMaximumOptions{
			MaximumNumberOfPollers: p.Maximum,
		}), nil
	case "autoscaling":
		return worker.NewPollerBehaviorAutoscaling(worker.PollerBehaviorAutoscalingOptions{
			InitialNumberOfPollers: p.Initial,
			MinimumNumberOfPollers: p.Minimum,
			MaximumNumberOfPollers: p.Maximum,
		}), nil
	default:
		return nil, fmt.Errorf("unsupported poller behavior type: %q", p.Type)
	}
}

// WorkflowInfo describes a single worker workflow.
type WorkflowInfo struct {
	// Name is the workflow type name.
	Name string `json:"name"`
	// VersioningBehavior sets the versioning behavior for the workflow.
	VersioningBehavior workflow.VersioningBehavior `json:"versioning_behavior,omitzero"`
	// Dynamic marks this workflow as the catch-all handler registered with RegisterDynamicWorkflow.
	Dynamic bool `json:"dynamic,omitzero"`
}

// ActivityInfo describes a single worker activity.
type ActivityInfo struct {
	// Name is the public activity name.
	Name string `json:"name"`
}

// NexusServiceInfo describes a Nexus service registered on the worker.
type NexusServiceInfo struct {
	Name       string   `json:"name"`
	Operations []string `json:"operations"`
}

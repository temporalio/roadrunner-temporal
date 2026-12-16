package internal

import (
	"encoding/json"

	"github.com/roadrunner-server/errors"
	"go.temporal.io/sdk/worker"
)

const (
	pollerBehaviorSimpleMaximum = "simple_maximum"
	pollerBehaviorAutoscaling   = "autoscaling"
)

type pollerBehavior struct {
	Type    string `json:"type"`
	Minimum int    `json:"minimum"`
	Initial int    `json:"initial"`
	Maximum int    `json:"maximum"`
}

func (b *pollerBehavior) toSDK() (worker.PollerBehavior, error) {
	switch b.Type {
	case pollerBehaviorSimpleMaximum:
		return worker.NewPollerBehaviorSimpleMaximum(worker.PollerBehaviorSimpleMaximumOptions{
			MaximumNumberOfPollers: b.Maximum,
		}), nil
	case pollerBehaviorAutoscaling:
		return worker.NewPollerBehaviorAutoscaling(worker.PollerBehaviorAutoscalingOptions{
			MinimumNumberOfPollers: b.Minimum,
			InitialNumberOfPollers: b.Initial,
			MaximumNumberOfPollers: b.Maximum,
		}), nil
	default:
		return nil, errors.Errorf("unknown poller behavior type %q", b.Type)
	}
}

type workerOptions struct {
	*worker.Options
	NexusTaskPollerBehavior *pollerBehavior `json:"NexusTaskPollerBehavior"`
}

// UnmarshalJSON decodes the poller behavior, because worker.Options holds it as an interface.
func (w *WorkerInfo) UnmarshalJSON(data []byte) error {
	type plain WorkerInfo

	options := workerOptions{Options: &w.Options}
	info := struct {
		*plain
		Options *workerOptions `json:"options"`
	}{plain: (*plain)(w), Options: &options}

	if err := json.Unmarshal(data, &info); err != nil {
		return err
	}

	if options.NexusTaskPollerBehavior == nil {
		return nil
	}

	behavior, err := options.NexusTaskPollerBehavior.toSDK()
	if err != nil {
		return err
	}
	w.Options.NexusTaskPollerBehavior = behavior

	return nil
}

package rrtemporal

import (
	"context"
	"time"

	"github.com/roadrunner-server/errors"
	"github.com/roadrunner-server/goridge/v4/pkg/frame"
	"github.com/roadrunner-server/pool/v2/payload"
	"github.com/temporalio/roadrunner-temporal/v6/api"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
)

func WorkerInfo(c api.Codec, p api.Pool, rrVersion string, wwPID int) ([]*internal.WorkerInfo, error) {
	const op = errors.Op("workflow_definition_init")

	pl := &payload.Payload{}
	err := c.Encode(&internal.Context{}, pl, &internal.Message{ID: 0, Command: internal.GetWorkerInfo{
		RRVersion: rrVersion,
		WWPID:     wwPID,
	}})
	if err != nil {
		return nil, errors.E(op, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	ch := make(chan struct{}, 1)
	resp, err := p.Exec(ctx, pl, ch)
	if err != nil {
		return nil, errors.E(op, err)
	}

	var r *payload.Payload
	select {
	case pld, ok := <-resp:
		if !ok || pld == nil {
			return nil, errors.E(op, errors.Str("worker empty response"))
		}
		if pld.Error() != nil {
			return nil, errors.E(op, pld.Error())
		}
		if pld.Payload() == nil {
			return nil, errors.E(op, errors.Str("worker empty response"))
		}
		// Streaming is not supported for worker info responses.
		if pld.Payload().Flags&frame.STREAM != 0 {
			ch <- struct{}{}
			return nil, errors.E(op, errors.Str("streaming is not supported"))
		}

		r = pld.Payload()
	default:
		return nil, errors.E(op, errors.Str("worker empty response"))
	}

	wi := make([]*internal.WorkerInfo, 0, 2)
	err = c.DecodeWorkerInfo(r, &wi)
	if err != nil {
		return nil, errors.E(op, err)
	}

	return wi, nil
}

func WorkflowsInfo(wi []*internal.WorkerInfo) map[string]*internal.WorkflowInfo {
	workflowInfo := make(map[string]*internal.WorkflowInfo)

	for i := range wi {
		for j := range len(wi[i].Workflows) {
			workflowInfo[wi[i].Workflows[j].Name] = &wi[i].Workflows[j]
		}
	}

	return workflowInfo
}

func ActivitiesInfo(wi []*internal.WorkerInfo) map[string]*internal.ActivityInfo {
	activitiesInfo := make(map[string]*internal.ActivityInfo)

	for i := range wi {
		for j := range len(wi[i].Activities) {
			activitiesInfo[wi[i].Activities[j].Name] = &wi[i].Activities[j]
		}
	}

	return activitiesInfo
}

func NexusServicesInfo(wi []*internal.WorkerInfo) map[string]*internal.NexusServiceInfo {
	nexusInfo := make(map[string]*internal.NexusServiceInfo)

	for i := range wi {
		for j := range wi[i].NexusServices {
			ns := &wi[i].NexusServices[j]
			nexusInfo[ns.Name] = ns
		}
	}

	return nexusInfo
}

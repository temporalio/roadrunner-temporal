package rrtemporal

import (
	"context"

	"github.com/roadrunner-server/errors"
	"github.com/roadrunner-server/pool/v2/pool/static_pool"
)

func (p *Plugin) activityPool(op errors.Op) (*static_pool.Pool, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if p.stopped {
		return nil, errors.E(op, errors.Str("plugin is stopped"))
	}

	if p.config != nil && p.config.DisableActivityWorkers {
		return nil, errors.E(op, errors.Str("activity workers are disabled"))
	}

	if p.actP == nil {
		return nil, errors.E(op, errors.Str("worker pool is not initialized"))
	}

	return p.actP, nil
}

func (p *Plugin) AddWorker() error {
	const op = errors.Op("temporal_add_worker")

	actP, err := p.activityPool(op)
	if err != nil {
		return err
	}

	return actP.AddWorker()
}

func (p *Plugin) RemoveWorker(ctx context.Context) error {
	const op = errors.Op("temporal_remove_worker")

	actP, err := p.activityPool(op)
	if err != nil {
		return err
	}

	return actP.RemoveWorker(ctx)
}

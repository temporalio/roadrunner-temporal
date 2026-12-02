package rrtemporal

import (
	"context"

	"github.com/roadrunner-server/errors"
)

func (p *Plugin) AddWorker() error {
	const op = errors.Op("temporal_add_worker")

	p.mu.RLock()
	defer p.mu.RUnlock()

	if p.actP == nil {
		return errors.E(op, errors.Str("worker pool is not initialized"))
	}

	return p.actP.AddWorker()
}

func (p *Plugin) RemoveWorker(ctx context.Context) error {
	const op = errors.Op("temporal_remove_worker")

	p.mu.RLock()
	defer p.mu.RUnlock()

	if p.actP == nil {
		return errors.E(op, errors.Str("worker pool is not initialized"))
	}

	return p.actP.RemoveWorker(ctx)
}

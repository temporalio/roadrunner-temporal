package rrtemporal

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/roadrunner-server/errors"
	"github.com/temporalio/roadrunner-temporal/v6/aggregatedpool"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	"go.temporal.io/sdk/worker"
)

const (
	lambdaRuntimeAPIEnv = "AWS_LAMBDA_RUNTIME_API"
	minimumRunTime      = time.Second
)

func (p *Plugin) serveLambda(ctx context.Context) {
	p.log.Info("serving the lambda runtime api",
		"shutdown_buffer", p.config.Lambda.ShutdownBuffer.String(),
		"graceful_timeout", p.config.Lambda.GracefulTimeout.String(),
	)

	lambda.StartWithOptions(p.handleInvocation, lambda.WithContext(ctx))
}

func (p *Plugin) handleInvocation(ctx context.Context) error {
	const op = errors.Op("temporal_lambda_invocation")

	// Serialize invocations so concurrent Runtime API loops cannot overwrite shared workers.
	p.invocationMu.Lock()
	defer p.invocationMu.Unlock()

	if err := ctx.Err(); err != nil {
		return errors.E(op, err)
	}

	deadline, ok := ctx.Deadline()
	if !ok {
		return errors.E(op, errors.Str("the Runtime API did not provide an invocation deadline"))
	}

	stopAt := deadline.Add(-p.config.Lambda.ShutdownBuffer)

	runFor := time.Until(stopAt)
	if runFor < minimumRunTime {
		return errors.E(op, errors.Errorf(
			"insufficient invocation time: %s left after reserving a %s shutdown buffer",
			runFor, p.config.Lambda.ShutdownBuffer,
		))
	}

	if err := p.startInvocation(); err != nil {
		return errors.E(op, err)
	}

	p.log.Info("invocation started", "polling_for", runFor.String())

	waitUntil(ctx, stopAt)
	stopped := p.stopInvocation()

	if err := ctx.Err(); err != nil {
		return errors.E(op, err)
	}

	if stopped {
		return errors.E(op, errors.Str("plugin is stopped"))
	}

	p.log.Info("invocation finished", "remaining", time.Until(deadline).String())

	return nil
}

func waitUntil(ctx context.Context, stopAt time.Time) {
	timer := time.NewTimer(time.Until(stopAt))
	defer timer.Stop()

	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

func (p *Plugin) startInvocation() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.stopped {
		return errors.Str("plugin is stopped")
	}

	if err := p.startTemporalWorkersLocked(p.config.Lambda.GracefulTimeout); err != nil {
		return err
	}

	p.inInvocation = true

	return nil
}

func (p *Plugin) stopInvocation() bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.stopTemporalWorkersLocked()
	p.inInvocation = false

	return p.stopped
}

// startTemporalWorkersLocked creates and starts Lambda-scoped Temporal workers.
// The caller must hold p.mu.
func (p *Plugin) startTemporalWorkersLocked(graceful time.Duration) error {
	workers, err := aggregatedpool.TemporalWorkers(
		p.getWfDef(),
		p.getActDef(),
		aggregatedpool.NewNexusHandler(p.codec, p.actP, p.log, p.config.Namespace),
		cloneWorkerInfo(p.temporal.workerInfo, graceful, p.log),
		p.log,
		p.temporal.client,
		p.temporal.interceptors,
		p.config.Interceptors,
	)
	if err != nil {
		return err
	}

	if err := startWorkerSlice(workers); err != nil {
		return err
	}

	p.temporal.workers = workers

	return nil
}

// stopTemporalWorkersLocked stops all active Temporal workers concurrently.
// The caller must hold p.mu.
func (p *Plugin) stopTemporalWorkersLocked() {
	stopWorkers(p.temporal.workers)
	p.temporal.workers = nil
}

// startWorkerSlice starts each worker and stops all created workers if any start fails.
func startWorkerSlice(workers []worker.Worker) error {
	for i := range workers {
		if err := workers[i].Start(); err != nil {
			stopWorkers(workers)
			return err
		}
	}

	return nil
}

// stopWorkers stops all workers concurrently so every task-queue poller stops at the same time.
func stopWorkers(workers []worker.Worker) {
	var wg sync.WaitGroup
	for _, w := range workers {
		wg.Go(w.Stop)
	}
	wg.Wait()
}

// cloneWorkerInfo copies worker definitions for one invocation and bounds WorkerStopTimeout by graceful.
func cloneWorkerInfo(source []*internal.WorkerInfo, graceful time.Duration, log *slog.Logger) []*internal.WorkerInfo {
	cloned := make([]*internal.WorkerInfo, 0, len(source))
	for _, src := range source {
		copied := *src
		copied.Options.Interceptors = nil

		switch {
		case copied.Options.WorkerStopTimeout <= 0:
			copied.Options.WorkerStopTimeout = graceful
		case copied.Options.WorkerStopTimeout > graceful:
			if log != nil {
				log.Warn(
					"clamping worker stop timeout to lambda graceful_timeout",
					"taskqueue", copied.TaskQueue,
					"configured", copied.Options.WorkerStopTimeout,
					"graceful_timeout", graceful,
				)
			}
			copied.Options.WorkerStopTimeout = graceful
		}

		cloned = append(cloned, &copied)
	}

	return cloned
}

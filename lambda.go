package rrtemporal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/roadrunner-server/errors"
	"github.com/temporalio/roadrunner-temporal/v6/aggregatedpool"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	"go.temporal.io/sdk/worker"
)

const (
	lambdaRuntimeAPIEnv      = "AWS_LAMBDA_RUNTIME_API"
	lambdaAPIVersion         = "2018-06-01"
	lambdaHeaderRequestID    = "Lambda-Runtime-Aws-Request-Id"
	lambdaHeaderDeadlineMS   = "Lambda-Runtime-Deadline-Ms"
	lambdaHeaderErrorType    = "Lambda-Runtime-Function-Error-Type"
	lambdaContentTypeJSON    = "application/json"
	lambdaErrorTypeUnhandled = "Unhandled"
	lambdaPostTimeout        = 10 * time.Second
	minimumRunTime           = time.Second
)

type lambdaRuntimeClient struct {
	baseURL    string
	httpClient *http.Client
}

type lambdaInvocation struct {
	requestID  string
	deadlineMS string
}

type lambdaErrorBody struct {
	Message string `json:"errorMessage"`
	Type    string `json:"errorType"`
}

func newLambdaRuntimeClient(address string) *lambdaRuntimeClient {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Bypass HTTP_PROXY so link-local Lambda Runtime API requests stay direct.
	transport.Proxy = nil

	return &lambdaRuntimeClient{
		baseURL: "http://" + address + "/" + lambdaAPIVersion + "/runtime/invocation/",
		httpClient: &http.Client{
			Timeout:   0,
			Transport: transport,
		},
	}
}

func (c *lambdaRuntimeClient) next(ctx context.Context) (*lambdaInvocation, error) {
	endpoint := c.baseURL + "next"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil) //nolint:gosec // Requests the local AWS_LAMBDA_RUNTIME_API endpoint configured by Lambda.
	if err != nil {
		return nil, fmt.Errorf("construct lambda next request: %w", err)
	}

	resp, err := c.httpClient.Do(req) //nolint:gosec // Requests the local AWS_LAMBDA_RUNTIME_API endpoint configured by Lambda.
	if err != nil {
		return nil, fmt.Errorf("poll lambda next invocation: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("lambda next returned status %d", resp.StatusCode)
	}

	requestID := resp.Header.Get(lambdaHeaderRequestID)
	if requestID == "" {
		return nil, errors.Str("lambda next response missing request ID header")
	}

	return &lambdaInvocation{
		requestID:  requestID,
		deadlineMS: resp.Header.Get(lambdaHeaderDeadlineMS),
	}, nil
}

func (c *lambdaRuntimeClient) respond(ctx context.Context, requestID string) error {
	return c.post(ctx, c.baseURL+url.PathEscape(requestID)+"/response", []byte("null"), "")
}

func (c *lambdaRuntimeClient) reportError(ctx context.Context, requestID string, invokeErr error) error {
	payload, err := json.Marshal(lambdaErrorBody{
		Message: invokeErr.Error(),
		Type:    "errorString",
	})
	if err != nil {
		return fmt.Errorf("marshal lambda error response: %w", err)
	}

	return c.post(ctx, c.baseURL+url.PathEscape(requestID)+"/error", payload, lambdaErrorTypeUnhandled)
}

func (c *lambdaRuntimeClient) post(ctx context.Context, endpoint string, body []byte, errorType string) error {
	postCtx, cancel := context.WithTimeout(ctx, lambdaPostTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(postCtx, http.MethodPost, endpoint, bytes.NewReader(body)) //nolint:gosec // Posts to the local AWS_LAMBDA_RUNTIME_API endpoint configured by Lambda.
	if err != nil {
		return fmt.Errorf("construct lambda post request: %w", err)
	}
	req.Header.Set("Content-Type", lambdaContentTypeJSON)
	if errorType != "" {
		req.Header.Set(lambdaHeaderErrorType, errorType)
	}

	resp, err := c.httpClient.Do(req) //nolint:gosec // Posts to the local AWS_LAMBDA_RUNTIME_API endpoint configured by Lambda.
	if err != nil {
		return fmt.Errorf("post to lambda runtime API %s: %w", endpoint, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("lambda runtime API %s returned status %d", endpoint, resp.StatusCode)
	}

	return nil
}

func (p *Plugin) serveLambda(ctx context.Context, runtimeAPI string, errCh chan<- error, done chan struct{}) {
	defer close(done)

	p.log.Info("serving the lambda runtime api",
		"shutdown_buffer", p.config.Lambda.ShutdownBuffer.String(),
		"graceful_timeout", p.config.Lambda.GracefulTimeout.String(),
	)

	if err := p.runLambdaLoop(ctx, runtimeAPI); err != nil && ctx.Err() == nil {
		p.log.Error("lambda runtime API loop failed", "error", err)
		select {
		case errCh <- err:
		default:
		}
	}
}

func (p *Plugin) runLambdaLoop(ctx context.Context, runtimeAPI string) error {
	client := newLambdaRuntimeClient(runtimeAPI)
	defer client.httpClient.CloseIdleConnections()

	for {
		inv, err := client.next(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}

			return err
		}

		deadlineMS, parseErr := strconv.ParseInt(inv.deadlineMS, 10, 64)
		if parseErr != nil {
			if err := client.reportError(ctx, inv.requestID, fmt.Errorf("failed to parse deadline: %w", parseErr)); err != nil {
				if ctx.Err() != nil {
					return nil
				}

				return err
			}
			continue
		}

		invokeCtx, cancel := context.WithDeadline(ctx, time.UnixMilli(deadlineMS))
		invokeErr, panicked := p.invokeWithRecovery(invokeCtx)
		cancel()

		if ctx.Err() != nil {
			return nil
		}

		if invokeErr != nil {
			if err := client.reportError(ctx, inv.requestID, invokeErr); err != nil {
				if ctx.Err() != nil {
					return nil
				}

				return err
			}
			if panicked {
				return invokeErr
			}
			continue
		}

		if err := client.respond(ctx, inv.requestID); err != nil {
			if ctx.Err() != nil {
				return nil
			}

			return err
		}
	}
}

func (p *Plugin) invokeWithRecovery(ctx context.Context) (err error, panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			err = fmt.Errorf("lambda invocation panicked: %v", r)
		}
	}()

	return p.handleInvocation(ctx), false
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
	p.resetMu.Lock()
	defer p.resetMu.Unlock()

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.stopped {
		return errors.Str("plugin is stopped")
	}

	wi := cloneWorkerInfo(p.temporal.workerInfo, p.config.Lambda.GracefulTimeout, p.log)
	if err := p.startTemporalWorkersLocked(wi); err != nil {
		return err
	}

	p.inInvocation = true

	return nil
}

func (p *Plugin) stopInvocation() bool {
	p.mu.Lock()
	p.inInvocation = false
	var workers []worker.Worker
	if p.temporal != nil {
		workers = p.temporal.workers
		p.temporal.workers = nil
	}
	stopped := p.stopped
	p.mu.Unlock()

	stopWorkers(workers)

	return stopped
}

// startTemporalWorkersLocked builds and starts Temporal workers from wi.
// The caller must hold p.mu.
func (p *Plugin) startTemporalWorkersLocked(wi []*internal.WorkerInfo) error {
	workers, err := aggregatedpool.TemporalWorkers(
		p.getWfDef(),
		p.getActDef(),
		aggregatedpool.NewNexusHandler(p.codec, p.actP, p.log, p.config.Namespace),
		wi,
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

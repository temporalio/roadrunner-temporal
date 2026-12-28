package aggregatedpool

import (
	"cmp"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"uuid"

	"github.com/roadrunner-server/errors"
	"github.com/temporalio/roadrunner-temporal/v6/api"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	tActivity "go.temporal.io/sdk/activity"
	temporalClient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/contrib/sysinfo"
	"go.temporal.io/sdk/converter"
	sdkinterceptor "go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

const tq = "taskqueue"

// ResolveInterceptors returns the WorkerInterceptors to apply.
// The built-in header context-bridging interceptor runs last (innermost) so it captures
// headers written by user interceptors before the SDK strips them.
// When enabledOrder is non-empty, only those named interceptors run in that order.
// When enabledOrder is empty, all registered interceptors run in sorted key order.
func ResolveInterceptors(
	interceptors map[string]api.Interceptor,
	enabledOrder []string,
) ([]sdkinterceptor.WorkerInterceptor, error) {
	result := make([]sdkinterceptor.WorkerInterceptor, 0, max(len(enabledOrder), len(interceptors))+1)

	if len(enabledOrder) > 0 {
		for _, name := range enabledOrder {
			intcpt, ok := interceptors[name]
			if !ok {
				return nil, errors.E(
					errors.Op("temporal_resolve_interceptors"),
					errors.Errorf("interceptor %q is not registered", name),
				)
			}

			result = append(result, intcpt.WorkerInterceptor())
		}
	} else {
		for _, name := range slices.Sorted(maps.Keys(interceptors)) {
			result = append(result, interceptors[name].WorkerInterceptor())
		}
	}

	result = append(result, NewWorkerInterceptor())
	return result, nil
}

// ResolveDataConverters returns the custom PayloadConverters to apply.
// When both inputs are empty, it returns nil, nil.
// When enabledOrder is non-empty, only those converters run in that order.
// When enabledOrder is empty, all registered converters run in sorted encoding order.
func ResolveDataConverters(
	converters map[string]converter.PayloadConverter,
	enabledOrder []string,
) ([]converter.PayloadConverter, error) {
	if len(enabledOrder) > 0 {
		result := make([]converter.PayloadConverter, 0, len(enabledOrder))
		for _, encoding := range enabledOrder {
			dc, ok := converters[encoding]
			if !ok {
				return nil, errors.E(
					errors.Op("temporal_resolve_data_converters"),
					errors.Errorf("data converter with encoding %q is not registered", encoding),
				)
			}
			result = append(result, dc)
		}
		return result, nil
	}

	if len(converters) == 0 {
		return nil, nil
	}

	result := make([]converter.PayloadConverter, 0, len(converters))
	for _, encoding := range slices.Sorted(maps.Keys(converters)) {
		result = append(result, converters[encoding])
	}
	return result, nil
}

// registerWorkflow runs workflow registration and converts any SDK panic into an error.
func registerWorkflow(register func(), name, taskQueue string) (err error) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}

		op := errors.Op("temporal_register_workflow")
		if msg, ok := r.(string); ok && strings.Contains(msg, "versioning behavior") {
			err = errors.E(op, errors.Errorf("workflow %q on task queue %q has no versioning behavior set while worker versioning is enabled; set a VersioningBehavior on the workflow or a DefaultVersioningBehavior on the worker", name, taskQueue))
			return
		}

		err = errors.E(op, errors.Errorf("failed to register workflow %q on task queue %q: %v", name, taskQueue, r))
	}()

	register()
	return nil
}

func recoverRegistration(op errors.Op, kind, name, taskQueue string, register func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.E(op, errors.Errorf("failed to register %s %q on task queue %q: %v", kind, name, taskQueue, r))
		}
	}()

	register()
	return nil
}

func registerActivity(register func(), name, taskQueue string) error {
	return recoverRegistration(errors.Op("temporal_register_activity"), "activity", name, taskQueue, register)
}

func registerNexusService(register func(), service, taskQueue string) error {
	return recoverRegistration(errors.Op("temporal_register_nexus_service"), "nexus service", service, taskQueue, register)
}

// TemporalWorkers creates Temporal workers for every WorkerInfo entry without mutating wi.
func TemporalWorkers(wDef *Workflow, actDef *Activity, nexusHandler *NexusHandler, wi []*internal.WorkerInfo, log *slog.Logger, tc temporalClient.Client, interceptors map[string]api.Interceptor, configuredInterceptors []string) ([]worker.Worker, error) {
	resolved, err := ResolveInterceptors(interceptors, configuredInterceptors)
	if err != nil {
		return nil, err
	}

	workers := make([]worker.Worker, 0, len(wi))

	for i := range wi {
		workerInfo := wi[i]
		log.Debug("worker info", "worker_info", workerInfo)

		taskQueue := cmp.Or(workerInfo.TaskQueue, temporalClient.DefaultNamespace)

		opts := workerInfo.Options
		if opts.Identity == "" {
			opts.Identity = fmt.Sprintf(
				"roadrunner:%s:%s",
				taskQueue,
				uuid.New().String(),
			)
		}
		opts.Interceptors = slices.Concat(opts.Interceptors, resolved)
		opts.SysInfoProvider = sysinfo.SysInfoProvider()

		wrk := worker.New(tc, taskQueue, opts)
		dynamicWorkflowRegistered := false

		for _, wf := range workerInfo.Workflows {
			if wf.Dynamic {
				if dynamicWorkflowRegistered {
					return nil, errors.E(
						errors.Op("temporal_workers"),
						errors.Errorf("multiple dynamic workflows configured on task queue %q", taskQueue),
					)
				}

				// Set LoadDynamicRuntimeOptions only when a behavior is declared.
				// Returning VersioningBehaviorUnspecified overrides DefaultVersioningBehavior in sdk-go.
				options := workflow.DynamicRegisterOptions{}
				if behavior := wf.VersioningBehavior; behavior != workflow.VersioningBehaviorUnspecified {
					options.LoadDynamicRuntimeOptions = func(workflow.LoadDynamicRuntimeOptionsDetails) (workflow.DynamicRuntimeOptions, error) {
						return workflow.DynamicRuntimeOptions{VersioningBehavior: behavior}, nil
					}
				}

				if err = registerWorkflow(func() {
					wrk.RegisterDynamicWorkflow(wDef, options)
				}, wf.Name, taskQueue); err != nil {
					return nil, err
				}
				dynamicWorkflowRegistered = true

				log.Debug("dynamic workflow registered", tq, taskQueue, "workflow name", wf.Name, "versioning_behavior", int(wf.VersioningBehavior))
				continue
			}

			if err = registerWorkflow(func() {
				wrk.RegisterWorkflowWithOptions(wDef, workflow.RegisterOptions{
					Name:                          wf.Name,
					VersioningBehavior:            wf.VersioningBehavior,
					DisableAlreadyRegisteredCheck: false,
				})
			}, wf.Name, taskQueue); err != nil {
				return nil, err
			}

			log.Debug("workflow registered", tq, taskQueue, "workflow name", wf.Name, "versioning_behavior", int(wf.VersioningBehavior))
		}

		if actDef.disableActivityWorkers {
			log.Debug("activity workers disabled", tq, taskQueue)
			if len(workerInfo.NexusServices) > 0 {
				log.Warn("activity workers disabled; skipping nexus services", tq, taskQueue, "count", len(workerInfo.NexusServices))
			}
			workers = append(workers, wrk)
			continue
		}

		for _, activity := range workerInfo.Activities {
			if err = registerActivity(func() {
				wrk.RegisterActivityWithOptions(actDef.execute, tActivity.RegisterOptions{
					Name:                          activity.Name,
					DisableAlreadyRegisteredCheck: false,
					SkipInvalidStructFunctions:    false,
				})
			}, activity.Name, taskQueue); err != nil {
				return nil, err
			}

			log.Debug("activity registered", tq, taskQueue, "activity name", activity.Name)
		}

		if nexusHandler != nil && len(workerInfo.NexusServices) > 0 {
			for _, ns := range workerInfo.NexusServices {
				svc, createErr := nexusHandler.CreateNexusService(taskQueue, ns.Name, ns.Operations)
				if createErr != nil {
					return nil, errors.E(errors.Op("temporal_register_nexus_service"), createErr)
				}
				if err = registerNexusService(func() {
					wrk.RegisterNexusService(svc)
				}, ns.Name, taskQueue); err != nil {
					return nil, err
				}

				log.Debug("nexus service registered", tq, taskQueue, "service", ns.Name, "ops", ns.Operations)
			}
		}

		workers = append(workers, wrk)
	}

	log.Debug("workers initialized", "num_workers", len(workers))

	return workers, nil
}

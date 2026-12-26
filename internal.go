package rrtemporal

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/roadrunner-server/errors"
	"github.com/roadrunner-server/pool/v2/pool"
	"github.com/temporalio/roadrunner-temporal/v6/aggregatedpool"
	"github.com/temporalio/roadrunner-temporal/v6/dataconverter"
	"github.com/temporalio/roadrunner-temporal/v6/internal/codec/proto"
	"github.com/temporalio/roadrunner-temporal/v6/internal/logger"
	tclient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/worker"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	staticPool "github.com/roadrunner-server/pool/v2/pool/static_pool"
)

const (
	APIKey string = "ApiKey"
)

func (p *Plugin) initPool() error {
	var err error
	var options []staticPool.Options

	if p.config.DisableActivityWorkers {
		options = append(options, staticPool.WithNumWorkers(0))
	}

	ap, err := p.server.NewPoolWithOptions(context.Background(), p.config.Activities, map[string]string{RrMode: pluginName, RrCodec: RrCodecVal}, p.log, options...)
	if err != nil {
		return err
	}

	customConverters, err := aggregatedpool.ResolveDataConverters(
		p.temporal.dataConverters, p.config.DataConverters,
	)
	if err != nil {
		return err
	}

	var dc converter.DataConverter
	if len(customConverters) > 0 {
		// Standard converters (Nil, ByteSlice, ProtoJSON, Proto) come first,
		// then custom converters, then JSON converter last as it accepts any value.
		pcs := make([]converter.PayloadConverter, 0, 5+len(customConverters))
		pcs = append(pcs,
			converter.NewNilPayloadConverter(),
			converter.NewByteSlicePayloadConverter(),
			converter.NewProtoJSONPayloadConverter(),
			converter.NewProtoPayloadConverter(),
		)
		pcs = append(pcs, customConverters...)
		pcs = append(pcs, converter.NewJSONPayloadConverter())
		dc = converter.NewCompositeDataConverter(pcs...)
	} else {
		dc = converter.GetDefaultDataConverter()
	}

	rrdc := dataconverter.NewDataConverter(dc)
	codec := proto.NewCodec(p.log, rrdc)

	// Activity and local-activity definitions share the activity pool.
	actDef := aggregatedpool.NewActivityDefinition(codec, ap, p.log, p.config.DisableActivityWorkers)
	laDef := aggregatedpool.NewLocalActivityFn(codec, ap, p.log)

	// Workflow pool: single dedicated worker with extended allocate timeout.
	wp, err := p.server.NewPool(
		context.Background(),
		&pool.Config{
			NumWorkers:      1,
			Command:         p.config.Activities.Command,
			AllocateTimeout: time.Hour * 240,
			// use the same timeout
			DestroyTimeout: p.config.Activities.DestroyTimeout,
			// no supervisor for the workflow worker
			Supervisor: nil,
		},
		map[string]string{RrMode: pluginName, RrCodec: RrCodecVal},
		nil,
	)
	if err != nil {
		return err
	}

	if len(wp.Workers()) < 1 {
		return errors.E(errors.Str("failed to allocate a workflow worker"))
	}

	// set all fields
	// we have only 1 worker for the workflow pool
	p.wwPID.Store(wp.Workers()[0].Pid())

	wfDef := aggregatedpool.NewWorkflowDefinition(codec, laDef.ExecuteLA, wp, p.log)

	// get worker information
	wi, err := WorkerInfo(codec, wp, p.rrVersion, int(p.wwPID.Load()))
	if err != nil {
		return err
	}

	if len(wi) == 0 {
		return errors.Str("worker info should contain at least 1 worker")
	}

	err = p.initTemporalClient(wi[0].PhpSdkVersion, wi[0].Flags, rrdc)
	if err != nil {
		return err
	}

	p.temporal.rrWorkflowDef.Store(wfDef)
	p.temporal.rrActivityDef.Store(actDef)
	p.codec = codec
	p.temporal.workerInfo = wi
	p.temporal.activities = ActivitiesInfo(wi)
	p.temporal.workflows = WorkflowsInfo(wi)
	p.temporal.nexusServices = NexusServicesInfo(wi)
	p.actP = ap
	p.wfP = wp

	if !p.lambdaMode {
		err = p.startWorkers(wfDef, actDef, aggregatedpool.NewNexusHandler(codec, ap, p.log, p.config.Namespace), wi)
		if err != nil {
			return err
		}
	}

	return nil
}

func (p *Plugin) getWfDef() *aggregatedpool.Workflow {
	return p.temporal.rrWorkflowDef.Load()
}

func (p *Plugin) getActDef() *aggregatedpool.Activity {
	return p.temporal.rrActivityDef.Load()
}

func (p *Plugin) initTemporalClient(phpSdkVersion string, flags map[string]string, dc converter.DataConverter) error {
	phpSdkVersion = cmp.Or(phpSdkVersion, clientBaselineVersion)

	if val := flags[APIKey]; val != "" {
		p.apiKey.Store(&val)
	}

	p.log.Debug("PHP-SDK version: " + phpSdkVersion)
	worker.SetStickyWorkflowCacheSize(p.config.CacheSize)

	heartbeatInterval := clampWorkerHeartbeatInterval(p.config.WorkerHeartbeatInterval, p.log)

	dialOpts := make([]grpc.DialOption, 0, 2)
	dialOpts = append(dialOpts, grpc.WithUnaryInterceptor(rewriteNameAndVersion(phpSdkVersion)))
	if os.Getenv("NO_PROXY") != "" {
		dialOpts = append(dialOpts, grpc.WithNoProxy())
	}

	opts := tclient.Options{
		HostPort:                p.config.Address,
		MetricsHandler:          p.temporal.mh,
		Namespace:               p.config.Namespace,
		Logger:                  logger.NewSlogAdapter(p.log),
		DataConverter:           dc,
		ExternalStorage:         p.temporal.externalStorage,
		WorkerHeartbeatInterval: heartbeatInterval,
		SdkName:                 clientNameHeaderValue,
		SdkVersion:              phpSdkVersion,
		ConnectionOptions: tclient.ConnectionOptions{
			TLS:         p.temporal.tlsCfg,
			DialOptions: dialOpts,
			// explicitly disable TLS if no config provided
			// because we're always using NewApiKeyDynamicCredentials which leads (from sdk-go 1.39) to TLS by default
			TLSDisabled: p.config.TLS == nil,
		},
		Credentials: tclient.NewAPIKeyDynamicCredentials(func(context.Context) (string, error) {
			if v := p.apiKey.Load(); v != nil {
				return *v, nil
			}

			return "", nil
		}),
	}

	var err error
	p.temporal.client, err = tclient.Dial(opts)
	if err != nil {
		return connectError(p.config.Address, err)
	}

	p.log.Info("connected to temporal server", "address", p.config.Address)

	return nil
}

// clampWorkerHeartbeatInterval bounds non-zero intervals to sdk-go's 1s to 60s range.
func clampWorkerHeartbeatInterval(heartbeatInterval time.Duration, log *slog.Logger) time.Duration {
	switch {
	case heartbeatInterval != 0 && heartbeatInterval < time.Second:
		if log != nil {
			log.Warn("worker_heartbeat_interval below 1s, using 1s", "configured", heartbeatInterval)
		}
		return time.Second
	case heartbeatInterval > 60*time.Second:
		if log != nil {
			log.Warn("worker_heartbeat_interval above 60s, using 60s", "configured", heartbeatInterval)
		}
		return 60 * time.Second
	default:
		return heartbeatInterval
	}
}

// connectError describes a failed connection to the Temporal server: it names the
// target address and hints that the server may not be ready yet, while wrapping the
// underlying cause with %w so errors.Is/As keep working.
func connectError(addr string, cause error) error {
	return fmt.Errorf("failed to connect to the Temporal server at %q: %w; ensure it is reachable and ready to accept connections", addr, cause)
}

func rewriteNameAndVersion(phpSdkVersion string) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		md, ok := metadata.FromOutgoingContext(ctx)
		if md == nil || !ok {
			return invoker(ctx, method, req, reply, cc, opts...)
		}

		md.Set(clientNameHeaderName, clientNameHeaderValue)
		md.Set(clientVersionHeaderName, phpSdkVersion)

		ctx = metadata.NewOutgoingContext(ctx, md)

		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

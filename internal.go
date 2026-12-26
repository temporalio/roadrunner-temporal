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
	staticPool "github.com/roadrunner-server/pool/v2/pool/static_pool"
	"github.com/temporalio/roadrunner-temporal/v6/aggregatedpool"
	"github.com/temporalio/roadrunner-temporal/v6/dataconverter"
	"github.com/temporalio/roadrunner-temporal/v6/internal/codec/proto"
	tclient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	sdklog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/worker"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

const (
	APIKey string = "ApiKey"
)

func (p *Plugin) initPool() (retErr error) {
	var (
		ap      *staticPool.Pool
		wp      *staticPool.Pool
		options []staticPool.Options
	)

	defer func() {
		if retErr == nil {
			return
		}

		p.stopTemporalWorkersLocked()
		if p.temporal.client != nil {
			p.temporal.client.Close()
			p.temporal.client = nil
		}
		p.temporal.rrWorkflowDef.Store(nil)
		p.temporal.rrActivityDef.Store(nil)
		p.temporal.dataConverter = nil
		p.codec = nil
		p.wfP = nil
		p.actP = nil

		if wp != nil {
			wp.Destroy(context.Background())
		}
		if ap != nil {
			ap.Destroy(context.Background())
		}
	}()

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
		// Place standard converters first, custom converters next, and JSON last.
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

	// Workflow pool uses one dedicated worker with an extended allocate timeout.
	wp, err = p.server.NewPool(
		context.Background(),
		&pool.Config{
			NumWorkers:      1,
			Command:         p.config.Activities.Command,
			AllocateTimeout: time.Hour * 240,
			DestroyTimeout:  p.config.Activities.DestroyTimeout,
			ResetTimeout:    p.config.Activities.ResetTimeout,
			Supervisor:      nil,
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

	p.wwPID.Store(wp.Workers()[0].Pid())

	wfDef := aggregatedpool.NewWorkflowDefinition(codec, laDef.ExecuteLA, wp, p.log)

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
	p.temporal.dataConverter = rrdc
	p.codec = codec
	p.temporal.workerInfo = wi
	p.temporal.activities = ActivitiesInfo(wi)
	p.temporal.workflows = WorkflowsInfo(wi)
	p.temporal.nexusServices = NexusServicesInfo(wi)
	p.actP = ap
	p.wfP = wp

	if !p.lambdaMode {
		err = p.startTemporalWorkersLocked(wi)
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
		Logger:                  sdklog.NewStructuredLogger(p.log),
		DataConverter:           dc,
		ExternalStorage:         p.temporal.externalStorage,
		WorkerHeartbeatInterval: heartbeatInterval,
		SdkName:                 clientNameHeaderValue,
		SdkVersion:              phpSdkVersion,
		ConnectionOptions: tclient.ConnectionOptions{
			TLS:         p.temporal.tlsCfg,
			DialOptions: dialOpts,
			// Disable TLS when no TLS config is provided because NewAPIKeyDynamicCredentials
			// enables TLS by default in sdk-go 1.39 and later.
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
		return fmt.Errorf("failed to connect to the Temporal server at %q: %w; ensure it is reachable and ready to accept connections", p.config.Address, err)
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

func rewriteNameAndVersion(phpSdkVersion string) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		md, ok := metadata.FromOutgoingContext(ctx)
		if md == nil || !ok {
			return invoker(ctx, method, req, reply, cc, opts...)
		}

		md = md.Copy()
		md.Set(clientNameHeaderName, clientNameHeaderValue)
		md.Set(clientVersionHeaderName, phpSdkVersion)

		ctx = metadata.NewOutgoingContext(ctx, md)

		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

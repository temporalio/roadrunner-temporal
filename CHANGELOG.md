# Changelog

## [6.3.1](https://github.com/temporalio/roadrunner-temporal/compare/v6.3.0...v6.3.1) (2026-12-26)


### Bug Fixes

* retry a local activity after a long backoff ([3161e58](https://github.com/temporalio/roadrunner-temporal/commit/3161e581b4065489a1a80a5773ac2ae977cb3253))
* retry a local activity after a long backoff ([3161e58](https://github.com/temporalio/roadrunner-temporal/commit/3161e581b4065489a1a80a5773ac2ae977cb3253))
* retry a local activity after a long backoff ([0c4335f](https://github.com/temporalio/roadrunner-temporal/commit/0c4335fc9d3ca3a3ac4fc933d35b019d422bb71c))
* send the heartbeat error to PHP ([b4b464e](https://github.com/temporalio/roadrunner-temporal/commit/b4b464e91a319047feae0c2f0433f1f4e417e906))
* send the heartbeat error to PHP ([b4b464e](https://github.com/temporalio/roadrunner-temporal/commit/b4b464e91a319047feae0c2f0433f1f4e417e906))
* send the heartbeat error to PHP ([8a4f660](https://github.com/temporalio/roadrunner-temporal/commit/8a4f660a84d1a7f1ed6f9a13882518d5a41d2f44))
* start local activities at attempt 1 ([ee9db2b](https://github.com/temporalio/roadrunner-temporal/commit/ee9db2b7756f687384be3c931a0fc594e556fdce))
* start local activities at attempt 1 ([ee9db2b](https://github.com/temporalio/roadrunner-temporal/commit/ee9db2b7756f687384be3c931a0fc594e556fdce))
* start local activities at attempt 1 ([5a799c9](https://github.com/temporalio/roadrunner-temporal/commit/5a799c95cd08dfba40b7343d5c96a040b4b80952))

## 6.3.0 (2026-12-10)

### 🎯 Core

- ✨ **Tagged StatsD metrics**: Add `temporal.metrics.statsd.tag_format` (`datadog`, `influxdb`, and `graphite`) for Temporal SDK StatsD metrics using `cactus/go-statsd-client/v5` native tag formatting, and flush and close the StatsD client during `Plugin.Stop()`. See [PR #906](https://github.com/temporalio/roadrunner-temporal/pull/906) and [roadrunner#1288](https://github.com/roadrunner-server/roadrunner/issues/1288).
- 🐛 **Single StatsD prefix**: Remove duplicate `Prefix` configuration on the StatsD client so `temporal.metrics.statsd.prefix` prepends `prefix.` once instead of `prefix.prefix.`. This changes emitted StatsD metric names when `prefix` is configured. See [PR #906](https://github.com/temporalio/roadrunner-temporal/pull/906) and [roadrunner#1288](https://github.com/roadrunner-server/roadrunner/issues/1288).
- 🐛 **Worker readiness**: Restore idle-worker (`fsm.StateReady`) behavior for `Ready()` checks while keeping nil-pool guards. See [PR #904](https://github.com/temporalio/roadrunner-temporal/pull/904).
- 📦 **Dependencies**: Remove `go.temporal.io/server` and `go.temporal.io/sdk/contrib/tally`, and update `goridge/v4` to `v4.0.2`, `go.temporal.io/api` to `v1.64.4`, and `aws-sdk-go-v2/service/s3` to `v1.117.1`. See [PR #899](https://github.com/temporalio/roadrunner-temporal/pull/899), [PR #900](https://github.com/temporalio/roadrunner-temporal/pull/900), [PR #901](https://github.com/temporalio/roadrunner-temporal/pull/901), [PR #902](https://github.com/temporalio/roadrunner-temporal/pull/902), [PR #904](https://github.com/temporalio/roadrunner-temporal/pull/904), and [PR #906](https://github.com/temporalio/roadrunner-temporal/pull/906).

## 6.2.1 (2026-12-03)

### 🎯 Core

- 🐛 **Nil worker pool guards**: Guard against uninitialized (`nil`) workflow and activity pools in `Workers()`, `Reset()`, `AddWorker()`, and `RemoveWorker()`. This prevents a nil-pointer panic when `rr workers` or informer RPC calls run before pools initialize or after `Serve()` fails during startup. See [PR #898](https://github.com/temporalio/roadrunner-temporal/pull/898) and [Issue #897](https://github.com/temporalio/roadrunner-temporal/issues/897).

## 6.2.0 (2026-12-01)

### 🎯 Core

- ✨ **Nexus support**: Serve Nexus operations from PHP workers, call Nexus operations from PHP workflows, and query registered service names over RPC with `temporal.GetNexusServiceNames`. See [PR #804](https://github.com/temporalio/roadrunner-temporal/pull/804).
- ✨ **External payload storage**: Configure `temporal.external_storage` with the built-in S3 driver (`driver: s3`) or a custom plugin implementing `api.StorageDriver`. See [PR #874](https://github.com/temporalio/roadrunner-temporal/pull/874).
- ✨ **AWS Lambda Runtime API**: Serve the AWS Lambda Runtime API via `temporal.lambda` when `AWS_LAMBDA_RUNTIME_API` is set, cycling Temporal task-queue workers per invocation and draining in-flight tasks before responding. See [PR #876](https://github.com/temporalio/roadrunner-temporal/pull/876) and [Issue #839](https://github.com/temporalio/roadrunner-temporal/issues/839).
- ✨ **Workflow cancellation reason**: Send the incoming cancellation `cause` on `CancelWorkflow` to PHP and forward the outgoing `reason` on `CancelExternalWorkflow` to Temporal. See [PR #881](https://github.com/temporalio/roadrunner-temporal/pull/881).
- 🐛 **Dynamic workflow versioning**: Pass the declared `versioning_behavior` of a dynamic workflow to `RegisterDynamicWorkflow` via `LoadDynamicRuntimeOptions`. See [PR #875](https://github.com/temporalio/roadrunner-temporal/pull/875).
- 🐛 **Worker readiness**: Treat active workers (`Ready` or `Working`) as ready in `Status()` and `Ready()` checks and guard against nil pools during startup. See [PR #880](https://github.com/temporalio/roadrunner-temporal/pull/880) and [roadrunner#2403](https://github.com/roadrunner-server/roadrunner/issues/2403).
- 📦 **Dependencies**: Update `goridge/v4` to `v4.0.1`, `pool/v2` to `v2.0.1`, `endure/v2` to `v2.7.2`, `aws-sdk-go-v2/config` to `v1.33.22`, `aws-sdk-go-v2/service/s3` to `v1.116.2`, test module RoadRunner plugins (`config/v6` `v6.0.1`, `logger/v6` `v6.0.1`, `rpc/v6` `v6.0.1`, `status/v6` `v6.0.1`), and the Go toolchain in `go.mod`, `tests/go.mod`, and `go.work` to `go1.27.4`. See [PR #883](https://github.com/temporalio/roadrunner-temporal/pull/883), [PR #886](https://github.com/temporalio/roadrunner-temporal/pull/886), [PR #888](https://github.com/temporalio/roadrunner-temporal/pull/888), and [PR #889](https://github.com/temporalio/roadrunner-temporal/pull/889).

## [6.1.0](https://github.com/temporalio/roadrunner-temporal/compare/v6.0.0...v6.1.0) (2026-11-25)


### Features

* **activity:** report activity reset in the heartbeat RPC response ([35a45c3](https://github.com/temporalio/roadrunner-temporal/commit/35a45c3644803ce1cc45b515765ea9d05f655053))

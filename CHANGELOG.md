# Changelog

## [6.2.0](https://github.com/temporalio/roadrunner-temporal/compare/v6.1.0...v6.2.0) (2026-12-01)


### Features

* add external payload storage with the S3 driver ([b43b949](https://github.com/temporalio/roadrunner-temporal/commit/b43b949cfc264b74fc329df8e828086afb3e6581))
* carry the workflow cancellation reason to and from PHP ([f1d7a0c](https://github.com/temporalio/roadrunner-temporal/commit/f1d7a0c06cc7a8143ff2f67544636e54f25dbf72))
* carry the workflow cancellation reason to and from PHP ([ec2a12d](https://github.com/temporalio/roadrunner-temporal/commit/ec2a12dd31eace0e3376386486118fc1e4cd4c8a))
* **lambda:** answer the AWS Lambda Runtime API from the plugin ([68fa364](https://github.com/temporalio/roadrunner-temporal/commit/68fa3643f2b903439da10726b63de8a3e0007159))
* Nexus implementation ([143a51c](https://github.com/temporalio/roadrunner-temporal/commit/143a51c1a82985891425527aed9dd4874bec07a6))


### Bug Fixes

* **extstore:** scope custom endpoint to the S3 client ([9f839af](https://github.com/temporalio/roadrunner-temporal/commit/9f839aff396873ce0b31746896d0fd504a2ca83f))
* **extstore:** upgrade s3driver to v0.4.0 ([9e9f858](https://github.com/temporalio/roadrunner-temporal/commit/9e9f8581c83e580f74a911df8e330bf5890d5122))
* **extstore:** validate plugin drivers and initialize S3 in Serve ([2ef2ad2](https://github.com/temporalio/roadrunner-temporal/commit/2ef2ad2545a6417ab67b2792873f8a12fca013c7))
* **lambda:** fix worker lifecycle, shutdown concurrency, and invocation guards ([6282925](https://github.com/temporalio/roadrunner-temporal/commit/62829259ec668577778d50aec70a74a1087776e2))
* **lambda:** track workflow worker PID atomically and preserve polling on exit ([b9633fa](https://github.com/temporalio/roadrunner-temporal/commit/b9633fad5029f95ffc9eef05779ed6822f50b016))
* **lambda:** validate lambda config in InitDefault and add schema ([b1fcb16](https://github.com/temporalio/roadrunner-temporal/commit/b1fcb16e41faf99878f4ebb9565eeaeb62ec5c13))
* **nexus:** avoid double-wrapping Nexus failures and drop legacy prefix ([1ef9d3c](https://github.com/temporalio/roadrunner-temporal/commit/1ef9d3c2e284db808eb4924df4594d9ca18d4bbb))
* **nexus:** fold nexus_caller.go into handler and fix caller edge cases ([6aab3fa](https://github.com/temporalio/roadrunner-temporal/commit/6aab3fa560b5d92af53b9427af28cada12f64dc8))
* **nexus:** remove broken CancelNexusOperationMethod push-cancel ([960b2be](https://github.com/temporalio/roadrunner-temporal/commit/960b2be435b7180de8bbd2b569a1634d483be24f))
* pass the versioning behavior of the dynamic workflow to the Go SDK ([a673cd7](https://github.com/temporalio/roadrunner-temporal/commit/a673cd78996f7d28c55fda146d4f0de6bae3de65))
* **schema:** align external_storage schema with config validation ([5204c4e](https://github.com/temporalio/roadrunner-temporal/commit/5204c4ec21078e66ec0123017cb4bb09459b4bb1))
* **status:** treat active workers as ready and guard against nil pools ([b7707bc](https://github.com/temporalio/roadrunner-temporal/commit/b7707bc39dc20dfcfaace59fd5738a9a2a099fee))
* **status:** treat active workers as ready and guard against nil pools ([1fe6f22](https://github.com/temporalio/roadrunner-temporal/commit/1fe6f22b28d1481d238b5ae767c4daee8801dd93))
* **tests:** eliminate worker lifetime race in status tests ([7a7d543](https://github.com/temporalio/roadrunner-temporal/commit/7a7d5430c3a9b30c4a82c47dd1e6f9b807180a81))
* **tests:** fix status test race and update CI and dependencies ([ad6e06a](https://github.com/temporalio/roadrunner-temporal/commit/ad6e06a3e0aa1a9e9247e4a5597ad418927a0c09))

## [6.1.0](https://github.com/temporalio/roadrunner-temporal/compare/v6.0.0...v6.1.0) (2026-11-25)


### Features

* **activity:** report activity reset in the heartbeat RPC response ([35a45c3](https://github.com/temporalio/roadrunner-temporal/commit/35a45c3644803ce1cc45b515765ea9d05f655053))

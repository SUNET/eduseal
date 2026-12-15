# Plan: Go sealer and verifier

The Go sealer (`internal/sealer`, `cmd/sealer`) and the Go verifier (`internal/apigw/verifier`) replace the Python sealer and validator. The verifier runs in-process inside apigw. There is no Python and no gRPC left in the repository.

## Status

Done and tested:
- Sealer: `internal/sealer/{hsm,queue,seal}` and `cmd/sealer`. Unit tests cover the queue service (with fakes) and sealing. An `integration` test seals through SoftHSM. The binary ran against a real NATS JetStream server and a SoftHSM token, in a Docker image too, and a PDF it sealed passed the Go verifier. That run was before the package refactor. After it, only the unit tests, the SoftHSM integration test and the image builds were repeated.
- Verifier: `internal/apigw/verifier`, wired into apigw. Tests cover both fixture PDFs, bad input and a Go-sealed PDF.
- gRPC and Python removed: the validator client, generated code, protobuf files, `src/`, `requirements*`, the Python Docker images and the `validator_N` config and compose services. The OpenTelemetry exporters now use OTLP over HTTP. Swagger is regenerated.
- Conventions: every stateful package has `New()` and a `Client` or `Service`. Configuration lives in `pkg/model`, errors in `pkg/helpers`. The NATS packages are called `queue`.
- Docker: `docker/sealer/{softhsm,lunahsm}` build the Go sealer, with Makefile targets and `sealer_1` and `sealer_2` compose services.

Not done:
- Luna HSM is untested. Its image builds but was never run.
- No differential suite against pyHanko (section 5). The Python tools are gone, so it needs pyHanko installed in the test harness.
- `modification_level` is phase (a) only.
- `metadata.field_name` is gone from the config: `pdfsign` names the field `Signature 1`, the Python sealer wrote `Signature1`.
- Not tested with NATS TLS, authentication or a cluster.
- The committed `developer_tools/pki` files still have the old root CA, which Go rejects. They must be regenerated with `create_pki.sh`.
- Tracing and metrics are off in a deployment that sets `common.tracing.enabled: false` or `common.metric.enabled: false`. Both default to `true`, so a configuration that already exports keeps doing so. A disabled block needs no address and no timeout.

## 0. Layout

```
cmd/apigw/main.go
cmd/sealer/main.go
internal/apigw/
    apiv1/         public API handlers
    httpserver/    gin server
    queue/         publishes seal requests, stores sealed documents from NATS
    verifier/      PDF verification, no I/O
internal/sealer/
    queue/         NATS JetStream consumer, retries, healthcheck file
    hsm/           PKCS#11 session
    seal/          PDF sealing
pkg/
    configuration/ loads and validates the YAML file
    model/         configuration and shared types
    helpers/       errors and validation
docker/sealer/{softhsm,lunahsm}/Dockerfile
```

Every stateful package has `New()` and a `Client` or `Service`. Both services read the same file named by `EDUSEAL_CONFIG_YAML`: `common`, plus `apigw` or `sealer`. `EDUSEAL_SERVICE_NAME` sets the sealer's name in logs and in the `sealer_backend` field of its replies.

## 1. PDF library: `pdfsign` (decided)

Required, all of which pyHanko provides today:
- Incremental update that preserves existing content and signatures.
- Invisible `Signature1` field with `adbe.pkcs7.detached`, SHA-256, and Location, Reason, Name and ContactInfo.
- CMS signature produced via a `crypto.Signer`.
- `/Info /Keywords = ["transaction_id:<id>"]` written in the same revision as the signature.

Decision: `github.com/digitorus/pdfsign` (v1.0.0) for signing and verifying, with `github.com/eclipse-keypont/pkcs11-go` as the PKCS#11 layer behind a `crypto.Signer`. `crypto11` was dropped: it needs a public key object next to the private key, and our token holds a private key and a certificate only. No fork and no own incremental writer. `pdfcpu` was rejected: it validates and removes signatures but cannot create them, and has no PKCS#11 support.

Findings so far:
- `pdfsign` signs with a `crypto.Signer`, supports `SubFilterAdbePKCS7Detached`, and has `PreSignCallback` / `UpdateObject` hooks for extra objects.
- It has no dedicated API for writing `/Info /Keywords`, but `SignData.Updates` (object ID to raw bytes) rewrites an existing object in the same revision as the signature. The spike used this for `/Keywords`, so no fork is needed. `Updates` replaces the whole object, so the sealer must read the existing `/Info`, merge in `/Keywords`, and write the result back.
- Encrypted PDFs fail in `pdfsign` with `encrypted PDF: invalid password`. The explicit trailer `/Encrypt` check is still needed so the pinned error string stays ours.
- Spike result (`pdfsign` v1.0.0, dev PKI key from file, unsigned pyHanko-generated PDF): pyHanko reports `intact` True, `valid` True, `coverage` `ENTIRE_FILE`, `modification_level` `NONE`, `docmdp_ok` True, and keywords `transaction_id:<id>`.
- Re-signing an already signed fixture works. pyHanko then reports the first signature as `ENTIRE_REVISION` with `FORM_FILLING`, as expected for a later revision.
- Its verifier already contains a DocMDP change checker (`verify/docmdp_changes.go`), which helps `docmdp_ok` and `modification_level`.
- `SignData.Signature.Info.Date` is set to `time.Now()` if zero.

- `pdfsign` omits `/Info` from the xref-stream trailer it writes (xref tables keep it). The verifier works around this by finding the last `/Info` reference in the raw bytes.
- `pdfsign` names the signature field `Signature N` (with a space), so `metadata.field_name` cannot be honoured.
- Its default verify policy requires a Document Signing EKU, which the production HARICA certificate lacks. The verifier clears the EKU lists and ignores key usage errors, as pyHanko does.

Still to check:
- Tolerance for malformed PDFs (`strict=False` in Python). A truncated input is rejected without a panic, but pyHanko's lenient repair is not matched.
- PKCS#11 signing is verified against SoftHSM by the `integration` test in `internal/sealer/hsm`. Luna HSM is untested.

Exit criterion: a PDF signed in Go validates in the current Python validator with `intact` and `valid` true and `coverage` `ENTIRE_FILE`. Met in the spike with a file key. The Python validator is now deleted, so this can only be re-checked with pyHanko directly.

## 2. Sealer (`internal/sealer`)

Reproduces the behaviour of the former Python sealer.

### Message flow
- Pull consumer `sealer` on stream `seal_stream` (subject `SEAL`, work-queue retention, explicit ack, `max_deliver` 5).
- Ensure the `seal_stream` and `cache_stream` streams and the `sealer` consumer exist, only when they are missing, so apigw's `internal/apigw/queue` stays the owner of their settings.
- Fetch one message at a time with a 1s timeout. Call `InProgress()` before and during retries.
- Input JSON is `{transaction_id, data}`. Output goes to subject `CACHE` as `{transaction_id, data, error, sealer_backend}` with the `Nats-Msg-Id` header copied over, then `Ack()`.
- Retry loop: `seal_retry.max_retries` (default 3) with `retry_delay` (default 2s). Re-init the PKCS#11 session between attempts. After the last failure, `Nak(delay)` and publish nothing.
- A pdf that cannot be sealed (see `helpers.InputError`) is not retried and does not re-init the session. The sealer publishes `{transaction_id, error, sealer_backend}` to `CACHE`, with the error title in `error`, and acks the request. apigw stores it and answers `GET /api/v1/pdf/{transaction_id}` with 400 and that title, so the caller learns why there is no seal.
- On publish or ack failure, `Nak` and return the error.

### Seal logic
Errors come from `pkg/helpers`. Errors about the pdf itself are sent to the caller, as described above. Any other failure, for example an HSM error, is retried and then nacked, so it only appears in the sealer log.

1. Decode `data` as base64, in the standard or the URL-safe alphabet (apigw validates standard base64 and forwards it unchanged). Error: `helpers.ErrNotBase64`.
2. Parse the PDF. Error: `helpers.ErrInvalidPDF`.
3. If the trailer has `/Encrypt`, return `helpers.ErrEncryptedPDF`. Without an `/Info` dictionary, return `helpers.ErrNoInfoDictionary`.
3b. If the pdf already holds a signature, return `helpers.ErrAlreadySigned`: a second signature leaves the first one without full coverage, so the document would not validate. The check looks at the field tree of the file and at the field tree of every earlier revision that wrote a `/ByteRange`, because an update can drop a signed field and leave the signature in an earlier revision, where the verifier still finds and counts it. A file with one revision, or with no `/ByteRange`, costs one pass over the bytes.
4. Set the keyword `transaction_id:<id>`.
5. Create the signer from `cert_label` and `key_label`, with raw-mechanism semantics (`CKM_RSA_PKCS` over a DigestInfo built in Go). Embed the signer certificate only.
6. Sign incrementally with `adbe.pkcs7.detached`, SHA-256 and the `metadata.*` values. The field is named `Signature 1` by `pdfsign`.
7. Check that the output starts with the input bytes, else return `helpers.ErrUnsupportedPDF`. This is a guard: older `pdfsign` versions searched the whole output for their signature placeholders, so input that contained the same text was overwritten. The `masv3971/pdfsign` fork fixes that from commit `036833f`, which also keeps the generation number of an updated object. The check turns any future regression into an error.
8. Read the output again, from its last trailer, and return `helpers.ErrUnsupportedPDF` unless: every object that was in use in the input is still in use with the same generation, `/Info` has the keyword for this transaction, and the file has exactly one signature that a reader reaches, whose byte range ends at the end of the file and whose value is filled in. `pdfsign` reported success for some inputs it could not update. The known case was a classic trailer that is not spaced as it expected (two spaces or a tab between a key and its value, a value on its own line, a newline after `/Root`), where it wrote the new trailer unchanged, so `/Root`, `/Size` and `/Prev` still pointed at the old revision. The `masv3971/pdfsign` fork fixes that from commit `034e7b2`, which builds the trailer from the reader's values, as the xref stream path does. This check stays as a guard: it turns any spelling that the library still gets wrong into an error, and the caller gets `unsupported_pdf`. The signature is not verified here, only found. It adds about one second for a 6 MB, 4000 page PDF.
9. Return standard base64 of the output. Log an error if sealing takes more than 4s.

### PKCS#11
- Settings: `module`, `label` (token), `pin`, optional `slot`, `key_label`, `cert_label`.
- Re-init means closing the session and module, then opening them again. A "user already logged in" error is tolerated.
- The token is chosen by `slot` if set, otherwise by `label`.
- Requires CGO.

### Process lifecycle
- NATS connect retries (`queue_retry`, defaults 10 and 3s).
- `MaxReconnects(-1)` with 5s reconnect wait, and callbacks that manage `/tmp/healthcheck`: create on connect, remove on disconnect, restore on reconnect, plus a periodic check.
- NATS TLS (`root_ca_path`, client cert and key, `server_name`) with hot reload through `pkg/certreloader` and `GetClientCertificate`.
- SIGINT/SIGTERM: finish the in-flight seal, drain NATS, remove the healthcheck file.

### Config
One `sealer` section (`pkcs11`, `metadata`, `seal_retry`, `queue_retry`) and the shared `common.queue`. The types are in `pkg/model`. Defaults are applied in `pkg/configuration`. `metadata.field_name` no longer exists (open decision 2).

## 3. Verifier (`internal/apigw/verifier`)

The validator is a quick call and no longer needs gRPC. The verifier is a plain in-process package called directly from apigw.

### Integration
- `apiv1` calls `verifier.Verify(ctx, data) (Result, error)`. There is no transport interface, no `grpc|local` mode flag, and no protobuf reply type.
- `Result` is a plain struct: `IntactSignature`, `ValidSignature`, `TransactionID`, `Coverage`, `ModificationLevel`, `DocMDPOK`, `Error`, `Backend`. The handler maps it to the existing JSON response, so the HTTP API does not change.
- Trust roots are configured as `apigw.verifier.validation_certificates_path` (default `/validation_roots`), with an optional `apigw.verifier.max_concurrent` (default 8), replacing the `validator_N` namespace.
- Load roots at startup with the Python rules: `.crt`, `.pem`, `.der`, skip bad files with a warning, fail if none load. The directory's mtime is polled at most once a second, and a failed reload keeps the previous pool.
- Per-call timeout from the request context (30s in the handler), and a semaphore to cap concurrent verifications. Python's active-validation counter and 30s drain are unnecessary because the apigw HTTP server already waits for in-flight requests.

### Behaviour to match `validator/run.py`
- Order of checks and errors: base64 decode (lenient, `validate=False`), `Error reading PDF`, `No signature found`, `Validation error …`, then `No transaction_id found in sealed PDF`.
- Validate only the first embedded signature.
- `intact_signature` = digest over the signed byte range matches and the CMS signature verifies, **and** `coverage == ENTIRE_FILE`. This is the tamper regression.
- `valid_signature` = intact, chain trusted to the roots, `docmdp_ok`, and no disallowed modification. OCSP responses and CRLs that are embedded in the signature are applied. Revocation is soft-fail, as in pyHanko, and by default it is not fetched at all.
- Optional revocation check, `apigw.verifier.revocation.enabled` (default off). The verifier never waits for a responder: pdfsign asks for OCSP responses and CRLs through an HTTP client whose transport answers from a cache, and a background poller refreshes the cache every `poll_interval` seconds (default 900). Data older than `max_age` seconds (default 86400) is not used, and the check then soft-fails: the certificate is accepted as if it had no revocation data. The first verification of a certificate finds nothing cached, so it soft-fails and starts the poller. The poller only fetches the addresses of certificates that chain to the trusted roots, because the addresses come from the uploaded pdf. The seals carry no trusted timestamp, so a revocation invalidates every seal that the certificate made, however old.
- Result fields: `coverage` (`UNCLEAR`, `CONTIGUOUS_BLOCK_FROM_START`, `ENTIRE_REVISION`, `ENTIRE_FILE`), `modification_level` (`NONE`, `LTA_UPDATES`, `FORM_FILLING`, `ANNOTATIONS`, `OTHER`), `docmdp_ok`, `transaction_id` (parsed from `/Keywords` by splitting on `:`) and `validation_backend`.

### Hard part
`modification_level` and `docmdp_ok` need a per-revision object diff (pyHanko's diff policy). Phase it:
- (a) `NONE`, `LTA_UPDATES` (DSS and doc-timestamp only), or `OTHER`. Anything unexpected becomes `OTHER`, which is the fail-closed direction.
- (b) Full `FORM_FILLING` and `ANNOTATIONS` rules.

Implemented so far: a simpler form of (a). `NONE` when the signature covers the entire file, otherwise `OTHER`. `LTA_UPDATES` is never reported. `docmdp_ok` is false for any file with data after the signature, and also when `pdfsign`'s DocMDP checker reports a violation.

## 4. Removed with gRPC validation (done)

- `proto/v1-validator.proto`, `internal/gen/validator/`, and the `proto-validator-golang` and `proto-validator-python` Makefile targets.
- The whole `pkg/grpcclient` package (the validator was its only user) and its wiring in `cmd/apigw/main.go` and `apiv1.New`.
- Config: `common.validator_nodes`, `common.validator_service_name`, `common.root_ca_path` (only the gRPC client read it), and the `validator_1` and `validator_2` sections in `config.yaml`.
- Deploy: `validator_1` and `validator_2` in `docker-compose.yaml`, `docker/validator/`, `DOCKER_TAG_VALIDATOR` and the `docker-*-validator` Makefile targets, and the validator TLS material in `developer_tools/create_pki.sh`.
- Python: all of `src/`, `requirements.in`, `requirements.txt`, `docker/python_base`, the Python sealer Dockerfiles and the Python targets in the Makefile. The two fixture PDFs moved to `internal/apigw/verifier/testdata`.
- Protobuf: `proto/` and `internal/gen/`. The sealer messages and the health reply are plain structs in `pkg/model`.
- OpenTelemetry: the trace and metric exporters use OTLP over gRPC, so `common.tracing.addr` and `common.metric.addr` must point at the collector's gRPC port (4317). Each block has `enabled`; when it is `false` the address and the timeout are not validated, no spans or metrics are recorded, and nothing is sent.
- Tracing in the sealer: apigw puts its trace context in the headers of the `SEAL` message (`uber-trace-id`, the Jaeger propagator). The sealer starts `sealer:handle` as a child of it, with one `sealer:seal` span per attempt, and puts its own context in the `CACHE` reply, where apigw continues the same trace in `queue:cache:handle`. A sealer with tracing disabled still hands the context on, so the trace of apigw is not cut. The sealer has no metrics.
- The generated Swagger docs now describe `apiv1.ValidateReply`.

## 5. Testing

Done:
- Go table tests over the untampered and tampered fixtures (the old `test_tamper_detection.py` cases), plus bad input and a PDF without a signature.
- A Go-sealed PDF verified by the Go verifier, and by pyHanko in the spike.
- SoftHSM integration test (build tag `integration`) in `internal/sealer/hsm`. Run it with `SOFTHSM2_CONF` and `PKI_DIR` set.
- `make test` already runs `go-test` from `.central/common.mk`.

Not done:
- Differential suite (CI, offline): run pyHanko and the Go verifier over the fixtures plus mutated variants (appended update, flipped byte, stripped signature, wrong keyword, missing transaction_id), comparing every result field. This replaces runtime shadow mode, since apigw can no longer call the Python validator. The Python validator is deleted, so pyHanko has to be called from the test harness directly.
- A CI job that runs the `integration` tests.

## 6. Build and deploy (done)

- `docker/apigw/Dockerfile` links statically (`--extldflags '-static'`). That does not work for a CGO and `dlopen` PKCS#11 binary, so the sealer has its own Dockerfiles.
- `docker/sealer/softhsm` and `lunahsm` build with `CGO_ENABLED=1` and dynamic linking on `debian:bookworm-slim`. The SoftHSM image ran end to end. The Luna image installs `opensc` and `opensc-pkcs11`, and does not include the Luna client libraries (the former Python Luna Dockerfile did not either). How those libraries reach the container is not checked here. `pkcs11.module` must point at them.
- Makefile: `docker-build-sealer-*` and `docker-push-sealer-*` targets and the tags `sealer_softhsm` and `sealer_lunahsm`. The Python targets are gone, and `make test` uses the central `go-test`.
- `go mod vendor` is run after dependency changes. `vendor/` is tracked.
- docker-compose: `sealer_1` and `sealer_2` run the SoftHSM image and read the `sealer` section. The queue username and password in `common.queue` are placeholders.

## 7. Rollout

1. Sealer: the Python sealer is deleted. Go sealers use the same durable `sealer` consumer, so a rolling deploy of replicas works.
2. Verifier: apigw uses the in-process verifier and the gRPC and Python validators are deleted, so there is no runtime fallback. Before this branch is released, run the differential suite (section 5) or accept that the verdicts have only been compared on the two fixtures. Revert the branch to go back.
3. Deployed configuration needs the new `sealer` section, `common.queue` for the sealer, and, unless `common.tracing.enabled` is `false`, the OTLP gRPC address and timeout for tracing.

## Open decisions

1. Fidelity target for `modification_level`: phase (a) only, or full pyHanko parity before cutover. The gRPC validator is already removed, so this now decides when the Go verifier is trusted in production, not when it replaces Python.
2. Signature field name. `pdfsign` hardcodes `Signature N`, so `metadata.field_name` cannot be honoured without a fork or a post-processing step. Decide whether any consumer depends on the name `Signature1`.
3. Whether the old `developer_tools/pki` files are regenerated for everyone, or the verifier accepts the old root without `basicConstraints`.

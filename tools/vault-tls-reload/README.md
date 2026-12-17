# V5 offline reload qualification

Linux amd64, unprivileged user, Go 1.26, procfs and pidfd support required.
Run from this module in a disposable local workspace with no real credentials.

```sh
export GOPROXY=off GOTOOLCHAIN=local
go vet ./...
go test -count=1 -race -cover -timeout 120s ./...
```

No main, deployment, RBAC, Kubernetes client or production transport exists.
The [observer](../vault-tls-guardian/README.md) cannot invoke this module.
Only the test creates a direct child copy of its own binary for SIGHUP.
Never point tests at a Vault installation.

## Safety contract

- Inputs.Current must independently verify issuer, ownership, current revision,
  approval, freshness, operational authorization, API stability and recovery
  readiness at every scan. This adapter is simulated. Approval binds one DER
  SHA-256 and revision for at most 15 minutes. Require an independently pinned
  cluster and member identities before any real adapter. Monitor JSON alone
  must never authorize action.
- Inspect confines reads to one projected generation, checks key pairing and
  validates CA, member and active DNS names and at least 24 hours remaining.
  No private key travels to the coordinator. Only the local fixture reads keys.
- Reader accepts distinct loopback endpoints. It checks verified health of
  every listener and sends a separate read credential only to the active
  [Autopilot state endpoint](https://developer.hashicorp.com/vault/api-docs/system/storage/raftautopilot).
  Require one cluster, one active aligned with leader, three healthy live
  voters named vault-0 through vault-2 and tolerance of one failure.
  Expired or untrusted served TLS blocks automation. Escalate manually.
- Run requires one private durable 0700 directory on a single host. Directory
  flock prevents local concurrency only. Keep audit.jsonl and per-member
  attempt files across runs. Fsync intent before sending. Matching listeners
  are skipped. Recheck all members around each standby then active. Changed
  leadership, identity, revision, generation, peer leaf or health stops work.
  One delivery per member and leaf, including uncertain delivery. Only
  verification retries, three reads spaced two seconds apart on the old leaf.
  Deadlines are three minutes overall, 15 seconds per scan, three seconds
  per HTTP request or delivery. Adapters must honor cancellation. Filesystem
  stalls require external supervision.
- Local delivery requires explicit enablement, same non-root UID, direct
  child, exact executable digest, server argument, start tick and pidfd.
  No PID fallback. A pidfd protects against PID reuse, not exec or concurrent
  projection changes after the last check. The fixture cannot target existing
  Vault pods. Do not weaken this boundary for deployment.

## Isolated drill and stop procedure

Use an isolated network with no production routes, synthetic CA, three
disposable Vault 1.21.2 members with matching node IDs and a dedicated
read-only Autopilot identity. Require separate approval for a real lab
launcher, member authentication and issuance adapter. Check actual
[listener reload behavior](https://developer.hashicorp.com/vault/docs/configuration/listener/tcp),
projection paths, process model and Autopilot response against fixtures.
Manually initialize the lab under operator control. Rotate a synthetic leaf
while the old one remains valid. Capture per-member fingerprints, role,
term, restart counters, audit order and synthetic VSO sync before and after.
Require two standbys then active, no restart or seal change, identical
membership, all listeners renewed and zero sends on repeat. Inject loss of
one voter, leadership change, key mismatch, expired TLS, stale authorization,
audit failure and a disabled agent. Require no further delivery.

Create DISABLE in the coordinator state directory and assert each local
stop file, withdraw approvals and stop scheduling. An in-flight signal
cannot be undone. Preserve markers and audit, recheck all listeners and
Raft manually, escalate partial convergence and never automatically revert
to an older certificate. Forward errors and STOP events to a separate
operator channel before activation. No restart, automatic unseal or
membership operations. Require approved distributed fencing or proven
singleton ownership, real identity binding, VSO checks, alert delivery,
[V4 clearance](../../docs/vault-v4-qualification.md) and both independent
[recovery drills](../../docs/vault-recovery-qualification.md) before production.

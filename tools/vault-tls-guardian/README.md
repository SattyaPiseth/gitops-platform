# Vault TLS guardian

V3 is a one-shot Linux monitor for three Vault 1.21.2 members. Automatic
mode reads cert-manager public issuance and Pod metadata, pins direct
member addresses and publishes a public evidence file. Manual mode
retains the V2 public-file workflow for diagnostics. Neither mode reads
Kubernetes Secrets, runs commands in pods, signals Vault or handles
unseal shares. The [external integration](integration/README.md) is
inactive and outside Argo CD discovery.

## Build and offline qualification

From this directory with Go 1.24+ and a race-enabled toolchain:

```bash
export GOPROXY=off GOTOOLCHAIN=local
test -z "$(gofmt -l .)"
go vet ./...
go test -race -cover -timeout 60s ./...
go build -o ./bin/vault-tls-guardian .
shellcheck integration/collect.sh
python3 -B integration/check.py ./bin/vault-tls-guardian
```

Tests create temporary public PEM files and ephemeral in-memory keys.
All integration requests use loopback fixtures with real TLS, production
SNI names and an injected test dialer. No kubeconfig or production DNS
is needed. The Go module has no external dependencies. Contract checks require
Python 3 with PyYAML, Bash, coreutils, jq and ShellCheck.

## Automatic collection

The production candidate takes `-api`, `-api-ca`, `-token-file`, `-state`
and `-pod-cidr` together with `-ca`. See the
[integration guide](integration/README.md) for access scope, validation,
atomic publication, scheduling and rollback. Use only this mode for
Zabbix. The externally managed API token never goes to Vault.

## Manual diagnostic inputs

For future approved monitoring only, supply two protected, local regular
files up to 256 KiB each. Use a trusted directory and replace inputs
atomically. Do not supply Kubernetes Secret exports or private keys.

- `-ca` contains the independently approved CA certificates in PEM format.
  They are the sole trust anchors. Review trust changes independently.
- `-issued` contains the approved public leaf first, followed by any
  intermediate certificates. Follow the [renewal guide](../../docs/manual-certificate-renewal-guide.md)
  to check Certificate ownership, issuer, approval, readiness and revision.
  Manual mode authenticates the chain and DNS identities, **not** the freshness or
  Kubernetes provenance of the supplied file. Reusing an old file can hide
  a missed renewal. Manual reports use MANUAL acquisition and UNKNOWN identity.

Run only from an approved network with direct pod DNS resolution and
private access to port 8200. The actual command contacts live members.
It is not an offline test.

```bash
timeout --kill-after=2s 25s ./bin/vault-tls-guardian \
  -ca "$CA_FILE" -issued "$ISSUED_FILE" -timeout 5s
```

Members are fixed to vault-0, vault-1 and vault-2 under
`vault-internal.vault.svc.cluster.local`. Do not substitute the active
service, a load balancer or the ingress. Validate that these names resolve
to the intended distinct pods before commissioning. Their shared wildcard
certificate alone cannot prove individual pod identity.

Each invocation makes at most three sequential GETs to `/v1/sys/health`.
No redirects, proxies, cookies, Vault tokens or explicit retries. TLS 1.2+
and per-member hostname verification are required. The per-member deadline
covers DNS through body read (100 ms to 10 s, default 5 s). Headers and
body are each limited to 16 KiB. Set the external watchdog above three
deadlines plus process overhead. A timed-out or absent result is unknown.

## Zabbix JSON contract, schema 2

Stdout is a single JSON object, including on input errors. Exit 0 means
the scoped checks passed. Exit 1 indicates an alert or approaching expiry.
Exit 2 means input, acquisition, lock or output failure. A collector should
retain valid JSON even on nonzero exits, alert on missing or malformed
output, and never replace an unavailable reading with the last healthy one.
When using Bash under `set -e`, capture the command in an `if` block.

| JSONPath | Meaning |
| --- | --- |
| `$.schema`, `$.mode` | Require 2 and monitor |
| `$.acquisition` | OK for validated API evidence, UNKNOWN for failure, MANUAL for file checks |
| `$.identity` | PINNED after distinct Pod ownership and address checks, otherwise UNKNOWN |
| `$.revision` | Verified Certificate revision for this run, zero when unavailable |
| `$.last_verified` | Last successful acquisition Unix time, zero without usable history |
| `$.checked_at` | UTC Unix seconds at start, independent of certificate freshness |
| `$.status` | OK, EXPIRING, ALERT or UNKNOWN |
| `$.error` | Optional sanitized configuration error code |
| `$.issued_status` | Public input chain and hostname validation |
| `$.issued.sha256`, `$.issued.not_after` | Verified leaf DER SHA-256 hex and Unix expiration |
| `$.active_count` | Observed HTTP 200 initialized unsealed active members |
| `$.members[0].name` | Fixed ordinal order, indexes 0 to 2 |
| `$.members[0].tls` | OK, EXPIRED, NOT_YET_VALID, HOSTNAME_INVALID, UNTRUSTED or other failure |
| `$.members[0].served.sha256`, `$.members[0].served.not_after` | Verified runtime leaf, absent without a verified response |
| `$.members[0].issued_vs_served` | MATCH, MISMATCH or UNKNOWN |
| `$.members[0].http_status`, `$.members[0].health` | Status when available and classified health |
| `$.members[0].mounted_vs_served`, `$.members[0].key_pair_match` | Always UNKNOWN |

Only HTTP 200 active or 429 standby with consistent initialized, sealed
and standby booleans count as available. Exactly one active and two
standbys are required. A 30-day expiry warning applies even on a matching
leaf. ALERT takes precedence over EXPIRING. Missing fields or failed
TLS never count as a match. A TIMEOUT before response headers can include
HTTP latency as well as connection setup. No raw response body is emitted.

## Boundaries and rollback

OK covers only the public leaf comparison, TLS and point-in-time HTTP
roles. It does not attest to mounted material, key pairing, Raft quorum,
VSO freshness, backups or reload eligibility. Role changes during a scan
can produce a transient alert. Recheck with fresh inputs, never signal
from a monitor result. See the [operator procedure](../../docs/manual-certificate-renewal-guide.md).

No Kubernetes rollback is required for this branch. If a later external
pilot causes load, disable its schedule, restore the previous approved
artifact and input configuration, record the monitoring gap and resume
manual verified checks. Do not revert Vault certificates or restart pods.
Independent etcd and Vault Raft backup qualification remain separate
prerequisites for any future reload work.

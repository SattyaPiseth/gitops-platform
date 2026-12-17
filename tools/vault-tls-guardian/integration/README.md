# External collection and Zabbix qualification

These are candidate artifacts for an isolated pilot. They have no connection
to the production Applications. Do not import, bind or enable them without
separate approval. See the [output contract](../README.md).

## Trust boundaries

Use one dedicated Linux observer outside the cluster with direct private
routing to the three Pod IPs on 8200 and the approved Kubernetes API. Keep
the executable, configuration and directories under trusted ownership.
Use different approved CA bundles for the API and Vault. The endpoint
origin must be HTTPS with no path or query. Restrict outbound routing
to the intended API, Vault pod range and external Zabbix destination.

[Observer RBAC](observer.yaml) is a namespace Role, ServiceAccount with
automount disabled and one RoleBinding. It permits only:

- GET Certificate vault-server and the three named Pods.
- LIST CertificateRequests in vault. Request names can vary and detecting
  duplicate current revisions requires visibility of the full set. RBAC
  cannot restrict list results by owner. This grants visibility of other
  requests and their metadata in this namespace. Pod GET also returns full
  Pod specs. Only required fields are decoded. Nothing logs raw responses.

No Secret, watch, write, token minting or exec permission is granted.
An approved external identity broker must supply and rotate a short-lived,
audience-correct bearer token in a private 0400 or 0600 regular file.
Never commit it or put its contents in arguments or environment variables.
The collector reads it once per run. Do not use a long-lived token Secret.

## Acquisition protocol

In automatic mode one run makes six successful-path logical API reads,
with a shared 15-second deadline and 2 MiB limit per response.

1. Require a Ready Certificate at its observed generation, positive
   revision, expected Secret reference and k8s-internal-ca ClusterIssuer.
   Reject pending issuance. Validate the deployed cert-manager version
   populates observedGeneration and validity dates before commissioning.
2. Request at most 64 CertificateRequests in a consistent list. Reject
   pagination, duplicate current revisions, invalid annotations or a future
   revision. Require one current Ready and Approved request with matching
   controller owner UID, name, namespace, issuer and revision. Reject denied,
   deleting, invalid and failed requests. Verify the public chain, dates
   against Certificate status and each DNS identity using the independent CA.
3. Read vault-0, vault-1 and vault-2 individually. Require Running,
   non-deleting Pods owned by the same vault StatefulSet UID. Reject
   duplicate UIDs, duplicate addresses and addresses outside the single
   approved Pod CIDR. Pin each TCP connection to that Pod IP while retaining
   its own DNS identity for SNI and certificate verification.
4. Re-read the Certificate and require stable UID, revision, readiness and
   resourceVersion. A changed object, denied request or deadline produces
   UNKNOWN. No fallback to an old or manual file.
5. Under a nonblocking exclusive directory lock, write the public PEM
   (base64 in JSON), revision, UIDs and verification time together to a
   0600 temporary file. Sync, close and rename to `issued.json` on the
   same filesystem. Preserve the prior generation on acquisition failure.
   Never decrease the recorded revision, substitute another request for
   the same revision or reuse the previous leaf as a new generation.
   Corrupt history, a future timestamp or Certificate recreation requires
   review. Investigate, archive the previous state securely, verify new
   ownership and authorize re-baselining before starting with fresh state.
6. Probe each pinned address once. A valid acquisition does not imply
   listener health. The next run revalidates all evidence even if the
   previous acquisition was recent. Missing history starts at timestamp
   zero. An old generation is never served from disk as fresh evidence.

The shared wildcard certificate cannot attest a process UID. Pinning
prevents DNS aliases from testing a single address repeatedly. Confirm
direct routing, no transparent proxy or NAT collapsing addresses, and
distinct destinations in staging. The Kubernetes reads are not a transaction
with the TCP probes. Pod replacement between reads and probes is a residual
risk. This monitor cannot authorize intervention.

## Candidate execution contract

Example invocation for an approved test environment only:

```bash
timeout --kill-after=2s 50s vault-tls-guardian \
  -ca "$VAULT_CA" -api "$API_ORIGIN" -api-ca "$API_CA" \
  -token-file "$TOKEN_FILE" -state "$STATE_DIR" -pod-cidr "$POD_CIDR"
```

Use an existing 0700 local state directory owned by the observer. All
scheduled invocations must share that directory on one host. The lock is
local, not distributed. Automatic runs have a 45-second network budget.
The outer watchdog also bounds local input or filesystem stalls.

[Service](vault-tls-guardian.service) and [timer](vault-tls-guardian.timer)
examples run after an initial delay, then 15 minutes after completion
with up to 30 seconds jitter. There is no immediate retry or catch-up.
They assume a dedicated vault-guardian user and group, the binary on
the system PATH, [collect.sh](collect.sh) in /usr/local/libexec/vault-guardian,
and /etc/vault-guardian/observer.env containing the path and address
variables above plus ZABBIX_HOST and SENDER_CONFIG. The service sets
STATE_DIR. Keep all files outside home directories. Exit 1 or 2 remains
visible to the scheduler even when alert delivery succeeds. Do not
configure automatic service restarts.

## Zabbix 7.0 staging checklist

1. Validate the installed server and sender versions. Import
   [zabbix-7.0.json](zabbix-7.0.json) into a disposable Zabbix first.
   Regenerate with `python3 template.py > zabbix-7.0.json` from this
   directory. CI verifies reproducibility and exercises a stub sender.
2. Link to a dedicated test host. Set the host macro
   `{$GUARDIAN.SENDER}` to the actual authorized sender address
   (default loopback). Use the exact technical host name for ZABBIX_HOST.
   Configure the external host to accept only authenticated TLS.
   SENDER_CONFIG must reference a dedicated, protected zabbix_sender
   compatible agent configuration with ServerActive and TLSConnect set
   to cert or psk, matching TLS files and, for certificate mode, trusted
   CA and restricted peer identity. Includes are rejected. Never point
   the only alert path through the production Kubernetes proxy.
3. Verify one trapper master and 19 dependent items. Simulate a normal
   scan, stale runtime leaf, restored leaf, expired listener, role failure,
   stale verified timestamp, API denial and two missed intervals. Check
   the 35-minute heartbeat and acquisition thresholds. An UNKNOWN scan
   can raise several dependent alarms. Group on service=vault-tls.
   Expiry escalation is at 30, 14, 7 and 1 days. Mismatch closes only
   on MATCH. Missing expiry cannot resolve an expiry incident.
4. Configure a site-owned trigger action filtered by the host and
   service tag with problem and **recovery operations** to the on-call
   media. Include event ID, host, trigger, timestamp and duration.
   Suppress duplicate notifications by incident, preserving escalation.
   Test delivery and recovery with a designated test recipient before
   approval. Templates do not install recipients, credentials or actions.
5. Simulate sender failure. Check nonzero service status and independent
   no-data alert even when no report can be sent. Verify runtime cost,
   six logical API reads per successful scan and no Kubernetes writes.

## Rollback

Stop and disable the external timer first. Record the monitoring gap,
preserve restricted evidence and resume manual verified TLS checks.
Remove the pilot action and template link after preserving incident
history. Revoke the pilot credential, then remove only its reviewed
binding, Role and dedicated account via their approved owner. Restore
the previous binary and manual workflow if necessary. V2 uses schema 1
and cannot feed this schema 2 template. Do not change Vault, cert-manager,
Shamir custody, Raft or the existing production Applications.

Track [etcd and Vault recovery evidence](../../../docs/vault-recovery-qualification.md)
independently. No backup permission is part of this integration.

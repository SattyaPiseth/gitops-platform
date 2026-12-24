# V4 monitoring qualification

Decision on 2026-12-17 is NO-GO for activation. Keep the
[observer package](../tools/vault-tls-guardian/integration/README.md)
offline. No template was imported or credentials issued.

| Check | Evidence and limits |
| --- | --- |
| Source | Management 01 reached the Kubernetes API with its existing context and three distinct Vault Pod IPs. This does not qualify the designated external observer. API requests timed out or lost routing and readyz failed etcd around 07:53 UTC. Readiness returned at 07:56 and 07:58. HDD latency remains a risk. |
| Trust | Configured API CA with verification enabled. All three listeners matched Ready revision 3 with the request-provided CA. The independently installed internal CA failed all three handshakes with unable to get local issuer. Check intermediate delivery and CA provenance before drawing conclusions. Never bootstrap trust from the observed request. |
| Authority | Observer SA, Role and binding absent. Static allowlist passed. Effective access, broker and audience unverified. Namespace-wide CertificateRequest listing exposes public issuance metadata for other requests too. |
| Zabbix | Proxy and agent image tags alpine-6.0.40. HTTPS version query to proxy upstream refused on 443. Actual frontend URL, server version and staging target unknown. The supplied export targets 7.0. |

## Exit procedure in approved staging

1. Obtain the observer host, approved API and Vault root bundles with separately
   verified fingerprints, Zabbix frontend URL, sandbox host and test-only action
   recipient. Record the [API version](https://www.zabbix.com/documentation/6.0/en/manual/api/reference/apiinfo/version)
   with HTTPS POST to api_jsonrpc.php using application/json-rpc and body
   `{"jsonrpc":"2.0","method":"apiinfo.version","params":{},"id":1}`.
   Confirm against the server binary version with its administrator. Require
   compatible import and proxy versions before proceeding.
2. Use a separate broker to deliver a projected, API-audience observer token
   into private runtime storage by atomic rename, mode 0600. Request 10 minutes,
   verify actual lifetime, refresh before expiry even between 15-minute polls.
   Never give the observer minting rights. With the observer context verify
   `kubectl auth can-i --list -n vault` and individual checks against the
   [exact rules](../tools/vault-tls-guardian/integration/observer.yaml).
   Require denials for other Pods, list Pods, get/list Secrets, create pods/exec,
   create serviceaccounts/token, impersonation and writes to workloads.
   Test wrong audience, expired token and rotation. Require UNKNOWN without
   fallback then fresh evidence. Record results without credentials.
3. Run one collector pass on that host using approved separate CA files.
   Require three unique current Pod UIDs and routes, DNS SAN verification
   per pinned IP, one active and two standby, matching issuance and no
   insecure fallback. Negative-test each trust bundle independently.
4. Import only on a disposable matching staging server. Use a new test host,
   sender allowlist and authenticated encrypted transport. Send synthetic
   healthy, mismatch, UNKNOWN and MATCH reports through the sender. Require
   mismatch to stay open until MATCH. Exercise expiry thresholds and member
   outage. Stop test input for 35 minutes plus evaluation delay and then resume.
   Record problem and recovery event IDs, timestamps and delivery receipts
   for each action. Check clock skew separately. Offline expression fixtures
   cannot establish server behavior or message delivery.
5. Stop the test sender, disable its test action, unlink the disposable host,
   revoke broker access and remove only staged artifacts. Preserve receipts.
   Any failure blocks activation. Keep [reload](../tools/vault-tls-reload/README.md)
   and [backup qualification](vault-recovery-qualification.md) independent.

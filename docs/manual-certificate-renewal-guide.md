# Manual Certificate Renewal Guide

This runbook covers manual renewal of cert-manager `Certificate` resources on
the production Kubernetes cluster. It does not cover API server, etcd,
kubelet, or front-proxy certificates. Kubernetes PKI lifecycle belongs to
Kubespray and must not be managed with `cmctl`.

Routine service-certificate renewal is automatic. Use manual renewal only for
a CA replacement, chain mismatch, compromised key, changed certificate
requirements, or a controlled issuance test.

## Trust model

| Issuer | Purpose |
| --- | --- |
| `ClusterIssuer/selfsigned-bootstrap` | Creates the internal root CA Certificate only. |
| `ClusterIssuer/k8s-internal-ca` | Issues service certificates from `cert-manager/k8s-internal-root-ca-secret`. |
| Namespace-scoped issuers | Protect CNPG, Barman, and GitLab PostgreSQL traffic independently. |

The public trust anchor is `ca.crt` in
`cert-manager/k8s-internal-root-ca-secret`. Never distribute `tls.key`.

## Safety rules

1. Renew one Certificate at a time.
2. Verify cluster and issuer health before starting.
3. Never edit `tls.crt` or `tls.key` and never delete a TLS Secret to force
   issuance.
4. Compare approved issuance revisions and SHA-256 leaf fingerprints.
   `Ready=True` may remain visible during issuance.
5. Verify the new chain before reloading a workload.
6. For Vault, reload standbys first and the active member last. Do not restart
   manually unsealed Vault pods merely to load a certificate.
7. Stop if the new chain fails or a workload becomes unhealthy.

## Preflight

```bash
kubectl get --raw='/readyz?verbose'
kubectl get nodes
kubectl get pods -A \
  --field-selector=status.phase!=Running,status.phase!=Succeeded
kubectl get clusterissuers.cert-manager.io
kubectl get certificates.cert-manager.io -A \
  -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,READY:.status.conditions[0].status,NOT-AFTER:.status.notAfter,ISSUER:.spec.issuerRef.name'
```

Proceed only when the API is ready, every node is `Ready`, no unexpected pod
is failed or pending, and the required issuer reports `Ready=True`.

Confirm authorization for the target namespace:

```bash
namespace=vault

kubectl auth can-i update certificates/status.cert-manager.io \
  -n "$namespace"
kubectl auth can-i get certificates.cert-manager.io -n "$namespace"
kubectl auth can-i get certificaterequests.cert-manager.io -n "$namespace"
```

Install `cmctl` using the official cert-manager instructions and verify its
checksum. Do not store downloaded tools in this repository.

### Where and how to run `cmctl`

Run `cmctl` from an authenticated management workstation such as
`ubuntu-24-04-mgmt-01`. It does not need to be installed on every control-plane
or worker node. Avoid installing administrative tools on workers.

Confirm the active Kubernetes context before using it:

```bash
kubectl config current-context
kubectl auth whoami
kubectl get --raw='/readyz'
```

If a checksum-verified temporary binary is available, run it by its absolute
path:

```bash
/tmp/cmctl-v2.5.0 version --client
```

Files under `/tmp` are temporary and may disappear after a reboot or system
cleanup. To keep the verified binary on the management workstation, install it
with controlled ownership and permissions:

```bash
sudo install \
  -o root -g root -m 0755 \
  /tmp/cmctl-v2.5.0 \
  /usr/local/bin/cmctl

command -v cmctl
cmctl version --client
```

The expected permanent path is `/usr/local/bin/cmctl`. A permanent installation
does not grant Kubernetes access by itself; `cmctl` uses the current kubeconfig
and the caller's Kubernetes RBAC permissions.

## Verify public issuance and authorize exceptional renewal

Use a separate operator workstation and an approved public CA bundle.
Do not derive the trust anchor from the object under examination. The guardian
[automatic collector](../tools/vault-tls-guardian/integration/README.md)
reads the API directly. The following manual diagnostic targets
the Vault Certificate and assumes Bash, jq and the observed numbered
CertificateRequest names. Stop if naming, issuer or ownership differs.

```bash
set -euo pipefail
umask 077
namespace=vault
certificate=vault-server
: "${CA_FILE:?Set the path to the independently approved CA bundle}"
review_dir="$(mktemp -d)"
cert="$(kubectl --request-timeout=10s -n "$namespace" get certificate "$certificate" -o json)"
revision="$(jq -er '
  select(.spec.issuerRef.kind=="ClusterIssuer" and .spec.issuerRef.name=="k8s-internal-ca")
  | select(any(.status.conditions[]?; .type=="Ready" and .status=="True"))
  | .status.revision | select(type=="number" and .>0)' <<<"$cert")"
uid="$(jq -er '.metadata.uid' <<<"$cert")"
kubectl --request-timeout=10s -n "$namespace" get certificaterequest "$certificate-$revision" -o json |
  jq -er --arg uid "$uid" --arg rev "$revision" '
    select(any(.metadata.ownerReferences[]?; .uid==$uid and .kind=="Certificate" and .controller==true))
    | select(.metadata.annotations["cert-manager.io/certificate-revision"]==$rev)
    | select(.spec.issuerRef.kind=="ClusterIssuer" and .spec.issuerRef.name=="k8s-internal-ca")
    | select(any(.status.conditions[]?; .type=="Approved" and .status=="True"))
    | select(any(.status.conditions[]?; .type=="Ready" and .status=="True"))
    | select(all(.status.conditions[]?; .type!="Denied" or .status!="True"))
    | .status.certificate | select(length>0)' |
  base64 --decode > "$review_dir/issued.pem"
openssl x509 -in "$review_dir/issued.pem" -noout -issuer -serial -dates -fingerprint -sha256
```

Record the UTC timestamp, revision and fingerprint. A stale runtime listener
after successful issuance does not warrant another renewal. If issuance
itself needs correction, obtain separate change approval before running
`cmctl renew "$certificate" -n "$namespace"`. Allow up to ten minutes for
issuance and projection. Recheck the public evidence after issuance in a
fresh directory. Require an increased revision and changed leaf for a
requested renewal. Escalate if the expected revision never arrives.

For another service, verify its own issuer and ownership, then check its
actual HTTPS endpoint with its approved CA and hostname. For example:

```bash
timeout 10s openssl s_client -connect "${hostname}:443" \
  -servername "$hostname" -verify_hostname "$hostname" \
  -CAfile "$CA_FILE" -verify_return_error </dev/null
```

## Workload reload behavior

Traefik watches TLS Secrets for routes where it terminates TLS. Verify the
live route after renewal. The Vault route uses TLS passthrough. Vault can
continue serving the previous leaf after Kubernetes projects new files.

### Vault reload procedure

1. From an approved host with member DNS resolution, use the
   [monitor-only utility](../tools/vault-tls-guardian/README.md) with
   `-ca "$CA_FILE" -issued "$review_dir/issued.pem"`. Record each member's
   fingerprint, expiry, role, pod UID and restart count. Evaluate the JSON
   even on exit 1. Check the external route separately using
   `hostname=vault.k8s.tss.local` and the verified HTTPS check above.
2. A mismatch identifies a stale listener candidate. Allow bounded
   projection time. Require a separately approved local check of the
   mounted leaf, chain and matching key without exporting private material.
   The guardian reports both local checks as `UNKNOWN` and cannot authorize a reload.
3. Stop on expired or untrusted TLS, uncertain identity, incomplete
   projection, changed issuer, sealed members, unstable API, leadership
   changes or degraded Raft. Escalate expired listeners through an
   independently authenticated emergency path. Never bypass verification.
4. For a separately approved manual intervention, require verified backups,
   three healthy voters, one active member and two unsealed standbys.
   Confirm roles from fresh direct health checks before every action.
   Acquire the maintenance lock. An authorized operator may send one
   SIGHUP to the uniquely identified Vault server process of a stale
   standby using the approved administrative procedure. Verify pod UID,
   process identity and certificate generation immediately beforehand.
   Process the remaining stale standby next and the active member last.
   Skip matching listeners. Never assume ordinal order or signal a guessed PID.
5. After each signal, allow up to 60 seconds for fresh verified connections
   to show the expected leaf. Verify unchanged UID, process and restart
   count, health, one active, all Raft voters and service availability.
   Stop on failure or ambiguous delivery. Never blindly repeat a signal.
   Release the maintenance lock when the intervention ends.
6. Check VaultConnection validity, VSO reconciliation errors and fresh
   successful sync evidence over two five-minute refresh cycles. A valid
   connection or existing secret MAC alone cannot prove freshness.
   Record incomplete evidence as partial recovery.
7. Roll back monitoring by disabling the external check and reverting its
   release. A signal cannot be undone by reverting Git. On partial reload
   stop, preserve healthy members and escalate to the incident lead for
   validated certificate replacement. Never restart or automatically
   unseal Shamir members. Keep the three-of-five custodian procedure
   separate. Do not change Raft membership.

## Separate application trust domains

Do not renew these Certificates using `k8s-internal-ca`:

- CNPG Barman client and server certificates use
  `Issuer/plugin-barman-cloud-selfsigned-issuer`.
- GitLab PostgreSQL server and replication certificates use
  `Issuer/gitlab-postgresql-tls-ca`.
- The GitLab PostgreSQL CA uses
  `Issuer/gitlab-postgresql-selfsigned`.

They are not expected to verify against `k8s-internal-root-ca-secret`.

## Root CA rotation warning

Leaf renewal is different from root CA rotation. Replacing the key or
certificate in `k8s-internal-root-ca-secret` does not guarantee immediate
renewal of existing leaves. Root rotation requires a planned trust-overlap
period, renewal and verification of every dependent Certificate, and removal
of the old trust anchor only after every consumer has migrated.

Do not renew or replace `Certificate/k8s-internal-root-ca` as part of ordinary
service-certificate maintenance.

## Final validation

```bash
kubectl get certificates.cert-manager.io -A
kubectl get applications.argoproj.io -n argocd
kubectl get nodes
kubectl get pods -A \
  --field-selector=status.phase!=Running,status.phase!=Succeeded
kubectl get volumes.longhorn.io -n longhorn-system
kubectl get pods -n vault
kubectl get vaultconnection default -n vault-secrets-operator-system
kubectl get --raw='/readyz'
```

## Official references

- [cert-manager `cmctl` reference](https://cert-manager.io/docs/reference/cmctl/)
- [cert-manager Certificate renewal](https://cert-manager.io/docs/usage/certificate/)
- [cert-manager CA issuer](https://cert-manager.io/docs/configuration/ca/)
- [Vault TCP listener configuration](https://developer.hashicorp.com/vault/docs/configuration/listener/tcp)

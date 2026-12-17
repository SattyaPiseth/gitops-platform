# Recovery evidence for Vault TLS changes

The [monitor](../tools/vault-tls-guardian/README.md) has no backup permissions
or dependency on either recovery workflow. Keep both workstreams open.
The following gates apply before approving a later production reload
mechanism. This checklist authorizes no backup, restore or unseal operation.

| Workstream | Last established evidence | Next qualification | Required proof |
| --- | --- | --- | --- |
| Kubernetes etcd 3.6.10 | Phase 0D.1 found five local historical files on management 01 sharing the database filesystem. The newest identified file was dated 21 September 2026 ICT. Integrity and independent copies were unverified. | Confirm an independent destination, owner, writer restrictions and recovery-key custody. Check remaining host and external schedules. | A current encrypted, independently retrievable generation, verified checksum, isolated etcd restore and Kubernetes bootstrap exercise. |
| Vault integrated Raft 1.21.2 | Three members in the assessed architecture. No independently qualified snapshot established. | Identify the existing schedule and destination. Review a separate backup identity scoped to snapshot read, isolated restore authorization, PKI and original Shamir share custody. | Verified external snapshot receipt and isolated recovery using the original seal material under the three-of-five custodian procedure. Validate expected test access without disclosing data. |

Neither Kubernetes resources nor replicated PVCs establish Vault Raft
recoverability. Ensure the recovery identity, original seal material and
backup decryption path are usable without production Vault or Kubernetes.
Keep shares, keys, snapshots and sensitive evidence outside Git.

For each service separately, record the accountable owner, approved RPO
and RTO, last verified UTC generation, retention and failure domain,
last isolated drill date, elapsed recovery time and outstanding gaps.
Publish only non-sensitive freshness and failure signals to external
Zabbix. Confirm alert delivery independently of the in-cluster proxy.

Legacy HDD storage remains degraded. Stagger snapshot windows, avoid
overlap with TLS work, qualify one bounded attempt at a time and stop on
control-plane deterioration. Destination approval and explicit production
authorization are still required. No VMware or SSD changes are implied.

## V3 handoff

Keep backup freshness separate from the TLS collector heartbeat. A fresh
issuance timestamp says nothing about a recovery point. The backup owner
should supply two independent destination-side receipts, one for etcd and
one for Vault. For each require a generation identifier, source snapshot
UTC time, destination verification UTC time, integrity result, independent
storage confirmation, retention expiry and the latest isolated restore
outcome. Check that verification follows acquisition and that the source
time meets the approved RPO. A failed upload leaves the previous verified
generation in force. Missing evidence stays unqualified.

The V3 observer has no access to backup locations or Vault storage APIs.
No new independent destination or recovery receipt was supplied for this
phase. Keep the two recovery reviews open regardless of TLS test results.

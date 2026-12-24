"""Emit a reproducible Zabbix 7.0 import in JSON format."""
import hashlib
import json
import uuid


def uid(key):
    return uuid.UUID(bytes=hashlib.sha256(("vault-guardian/" + key).encode()).digest()[:16],
                     version=4).hex


name = "Vault TLS Guardian"
group = {"uuid": uid("group"), "name": "Templates/Vault Guardian"}
master = "vault.guardian.json"
items = [{"uuid": uid(master), "name": "Vault monitor report", "key": master,
          "type": "TRAP", "value_type": "TEXT", "delay": "0", "history": "7d",
          "trends": "0", "allowed_hosts": "{$GUARDIAN.SENDER}"}]


def trigger(item, title, condition, severity="HIGH", recover=None):
    ref = f"/{name}/{item['key']}"
    rule = {
        "uuid": uid(title), "name": title,
        "expression": condition.replace("@", ref), "priority": severity,
        "recovery_mode": "EXPRESSION",
        "tags": [{"tag": "service", "value": "vault-tls"}]}
    if recover:
        rule.update(recovery_mode="RECOVERY_EXPRESSION",
                    recovery_expression=recover.replace("@", ref))
    item.setdefault("triggers", []).append(rule)


def dependent(key, title, path, numeric=False):
    key = "vault.guardian." + key
    entry = {"uuid": uid(key), "name": title, "key": key, "type": "DEPENDENT",
             "delay": "0", "history": "7d", "value_type": "UNSIGNED" if numeric else "CHAR",
             "master_item": {"key": master},
             "preprocessing": [{"type": "JSONPATH", "parameters": ["$." + path],
                                "error_handler": "CUSTOM_VALUE",
                                "error_handler_params": "0" if numeric else "UNKNOWN"}]}
    if not numeric:
        entry["trends"] = "0"
    items.append(entry)
    return entry


trigger(items[0], "Vault collector missing", "nodata(@,35m)=1")
trigger(dependent("heartbeat", "Collector timestamp", "checked_at", True),
        "Stale collector clock or replay", "abs(now()-last(@))>2100")
trigger(dependent("verified", "Last independent issuance check", "last_verified", True),
        "Vault issuance evidence stale", "abs(now()-last(@))>2100")
trigger(dependent("acquisition", "Acquisition", "acquisition"),
        "Vault evidence unavailable", 'last(@)<>"OK"')
trigger(dependent("identity", "Target identity", "identity"),
        "Vault pod addresses unverified", 'last(@)<>"PINNED"')
trigger(dependent("active", "Observed active members", "active_count", True),
        "Unexpected Vault active count", "last(@)<>1")
dependent("revision", "Verified revision", "revision", True)
dependent("status", "Monitor status", "status")
for i in range(3):
    label = f"vault-{i}"

    def field(suffix, path, numeric=False):
        return dependent(f"{suffix}[{label}]", f"{label} {suffix}",
                         f"members[{i}].{path}", numeric)

    trigger(field("tls", "tls"), f"{label} TLS validation failed", 'last(@)<>"OK"')
    trigger(field("match", "issued_vs_served"), f"{label} runtime certificate mismatch",
            'last(@)="MISMATCH"', recover='last(@)="MATCH"')
    trigger(field("health", "health"), f"{label} unavailable or unhealthy",
            'last(@)<>"ACTIVE" and last(@)<>"STANDBY"')
    expiry = field("expiry", "served.not_after", True)
    trigger(expiry, f"{label} expires within 30 days",
            "last(@)>0 and last(@)-now()<=2592000", "WARNING")
    trigger(expiry, f"{label} expires within 14 days",
            "last(@)>0 and last(@)-now()<=1209600", "AVERAGE")
    trigger(expiry, f"{label} expires within 7 days",
            "last(@)>0 and last(@)-now()<=604800")
    trigger(expiry, f"{label} expires within 24 hours",
            "last(@)>0 and last(@)-now()<=86400", "DISASTER")

    for rule in expiry["triggers"]:
        rule.update(recovery_mode="RECOVERY_EXPRESSION",
                    recovery_expression=f"last(/{name}/{expiry['key']})>0")

template = {"uuid": uid("template"), "template": name, "name": name,
            "groups": [{"name": group["name"]}], "items": items,
            "macros": [{"macro": "{$GUARDIAN.SENDER}", "value": "127.0.0.1"}]}
print(json.dumps({"zabbix_export": {"version": "7.0", "template_groups": [group],
                                   "templates": [template]}}, indent=2))

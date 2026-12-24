"""Offline transition contracts for the shipped expressions, not a Zabbix engine."""
import json
from pathlib import Path

template = json.loads(Path(__file__).with_name("zabbix-7.0.json").read_text())[
    "zabbix_export"]["templates"][0]
tested = 0


def check(item, index, expression, predicate, samples, recovery=None):
    global tested
    rule = item["triggers"][index]
    ref = f"/{template['template']}/{item['key']}"
    assert rule["expression"].replace(ref, "@") == expression
    if recovery:
        assert rule["recovery_mode"] == "RECOVERY_EXPRESSION"
        assert rule["recovery_expression"].replace(ref, "@") == recovery[0]
    else:
        assert rule["recovery_mode"] == "EXPRESSION"
    opened = False
    for value, expected in samples:
        opened = predicate(value) or (opened and recovery is not None and not recovery[1](value))
        assert opened == expected, rule["name"]
    tested += 1


for item in template["items"]:
    key = item["key"].split(".")[-1].split("[")[0]
    if key == "json":
        check(item, 0, "nodata(@,35m)=1", lambda gap: gap >= 2100,
              [(900, False), (2130, True), (0, False)])
    elif key in ("heartbeat", "verified"):
        check(item, 0, "abs(now()-last(@))>2100", lambda age: abs(age) > 2100,
              [(2100, False), (2101, True), (-2101, True), (10, False)])
    elif key in ("identity", "acquisition", "tls", "active"):
        good = {"identity": "PINNED", "active": 1}.get(key, "OK")
        check(item, 0, "last(@)<>" + json.dumps(good), lambda v: v != good,
              [(good, False), (0 if good == 1 else "UNKNOWN", True), (good, False)])
    elif key == "match":
        check(item, 0, 'last(@)="MISMATCH"', lambda v: v == "MISMATCH",
              [("MATCH", False), ("MISMATCH", True), ("UNKNOWN", True), ("MATCH", False)],
              ('last(@)="MATCH"', lambda v: v == "MATCH"))
    elif key == "health":
        check(item, 0, 'last(@)<>"ACTIVE" and last(@)<>"STANDBY"',
              lambda v: v not in ("ACTIVE", "STANDBY"),
              [("ACTIVE", False), ("UNKNOWN", True), ("STANDBY", False)])
    elif key == "expiry":
        now = 1800000000
        for i, days in enumerate((30, 14, 7, 1)):
            limit = days * 86400
            check(item, i, f"last(@)>0 and last(@)-now()<={limit}",
                  lambda v: 0 < v <= now + limit,
                  [(now + limit, True), (now - 1, True), (0, True), (now + limit + 1, False)],
                  ("last(@)>0", lambda v: v > 0))

assert tested == 27 == sum(len(i.get("triggers", [])) for i in template["items"])
print(f"{tested} offline problem/recovery contracts passed")

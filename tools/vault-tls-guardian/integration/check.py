"""Offline contract checks. No real Zabbix or Kubernetes connection."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import yaml

here = Path(__file__).resolve().parent
role, binding, account = yaml.safe_load_all((here / "observer.yaml").read_text())
assert role["kind"] == "Role" and binding["kind"] == "RoleBinding"
assert account["kind"] == "ServiceAccount" and not account["automountServiceAccountToken"]
for obj in (role, binding, account):
    assert obj["metadata"] == {"name": "vault-tls-observer", "namespace": "vault"}
assert binding["subjects"] == [dict(kind="ServiceAccount", **account["metadata"])]
assert binding["roleRef"]["kind"] == "Role" and binding["roleRef"]["name"] == role["metadata"]["name"]
assert role["rules"] == [
    dict(apiGroups=["cert-manager.io"], resources=["certificates"],
         resourceNames=["vault-server"], verbs=["get"]),
    dict(apiGroups=["cert-manager.io"], resources=["certificaterequests"], verbs=["list"]),
    dict(apiGroups=[""], resources=["pods"], resourceNames=["vault-0", "vault-1", "vault-2"],
         verbs=["get"])
]
for file in here.parent.glob("*.go"):
    if file.name.endswith("_test.go"):
        continue
    for forbidden in ("InsecureSkipVerify", "os/exec", "syscall.Kill", "pods/exec",
                      "/secrets", "SIGHUP", "X-Vault-Token"):
        assert forbidden not in file.read_text(), (file, forbidden)

raw = (here / "zabbix-7.0.json").read_bytes()
assert subprocess.check_output([sys.executable, here / "template.py"]) == raw
template = json.loads(raw)["zabbix_export"]["templates"][0]
master, *deps = template["items"]
assert master["type"] == "TRAP" and master["allowed_hosts"] == "{$GUARDIAN.SENDER}"
assert len(deps) == 19 and len({d["key"] for d in deps}) == len(deps)
assert any("nodata(" in t["expression"] for t in master["triggers"])
for item in deps:
    assert item["master_item"]["key"] == master["key"]
    for trigger in item.get("triggers", []):
        assert trigger["tags"][0]["value"] == "vault-tls"
        if "match[" in item["key"]:
            assert '="MATCH"' in trigger["recovery_expression"]

# Use the actual binary's configuration-error JSON. Other outcomes are simulated.
binary = Path(sys.argv[1]).resolve()
bad = subprocess.run([binary, "-mode", "reload"], capture_output=True, check=False)
assert bad.returncode == 2
report = json.loads(bad.stdout)
assert report["status"] == "UNKNOWN" and report["schema"] == 2
with tempfile.TemporaryDirectory() as tmp:
    root = Path(tmp)
    def stub(name, code):
        path = root / name
        path.write_text("#!/bin/bash\n" + code)
        path.chmod(0o700)
    stub("zabbix_sender", '[[ "$4" == host && "$6" == vault.guardian.json ]] || exit 9\n'
         'printf "%s" "$8" > "$CAPTURE"\nexit "$SEND_RC"')
    stub("vault-tls-guardian", 'printf "%s" "$FIXTURE"\nexit "$COLLECT_RC"')
    conf = root / "sender.conf"
    conf.write_text("TLSConnect=cert\n")
    capture = root / "received"
    for status, code, sender in [("UNKNOWN", 2, 0), ("ALERT", 1, 0),
                                 ("OK", 0, 0), ("OK", 0, 1), ("", 2, 0)]:
        report.update(status=status, acquisition="UNKNOWN" if code == 2 else "OK")
        env = dict(os.environ, PATH=tmp + os.pathsep + os.environ["PATH"],
                   FIXTURE=json.dumps(report) if status else "", CAPTURE=str(capture),
                   SEND_RC=str(sender), COLLECT_RC=str(code), VAULT_CA="ca",
                   API_ORIGIN="api", API_CA="ca", TOKEN_FILE="input",
                   POD_CIDR="range", STATE_DIR=tmp, ZABBIX_HOST="host", SENDER_CONFIG=str(conf))
        capture.unlink(missing_ok=True)
        result = subprocess.run([here / "collect.sh"], env=env, timeout=5, check=False)
        if status:
            assert result.returncode == (sender or code)
            assert json.loads(capture.read_text()) == report
        else:
            assert result.returncode != 0 and not capture.exists()
    conf.write_text("TLSConnect=unencrypted\n")
    assert subprocess.run([here / "collect.sh"], env=env, check=False).returncode != 0
print("PASS: RBAC allowlist, Go guardrails, Zabbix generation and sender contracts")

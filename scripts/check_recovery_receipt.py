"""Screen one authenticated destination receipt offline. Never read snapshot bytes."""
import argparse
import json
import sys
import time


def screen(service, receipt, now, rpo, rto, drill_age):
    if service not in ("etcd", "vault-raft") or not isinstance(receipt, dict):
        return False
    if receipt.get("service") != service or min(rpo, rto, drill_age) <= 0:
        return False
    generation = receipt.get("generation")
    if not isinstance(generation, str) or not generation.strip():
        return False
    for flag in ("independent", "encrypted", "integrity_verified", "isolated_restore_passed"):
        if receipt.get(flag) is not True:
            return False
    values = [receipt.get(k) for k in ("source", "verified", "retain_until",
                                       "drill_completed", "restore_seconds")]
    if any(type(v) is not int or v <= 0 for v in values):
        return False
    source, verified, retain, drill, elapsed = values
    return (now - rpo <= source <= verified <= now < retain
            and now - drill_age <= drill <= now and elapsed <= rto)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("service", choices=["etcd", "vault-raft"])
    for option in ("rpo", "rto", "drill-age"):
        parser.add_argument("--" + option, type=int, required=True, help="seconds")
    args = parser.parse_args()
    try:
        raw = sys.stdin.buffer.read(16385)
        ok = len(raw) <= 16384 and screen(args.service, json.loads(raw), int(time.time()),
                                         args.rpo, args.rto, args.drill_age)
    except (ValueError, RecursionError, OSError):
        ok = False
    print("METADATA_PASS" if ok else "UNQUALIFIED")
    sys.exit(0 if ok else 1)

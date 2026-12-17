#!/usr/bin/env bash
# One scheduled run. All paths and endpoint configuration are operator controlled.
set -euo pipefail
umask 077
: "${VAULT_CA:?}" "${API_ORIGIN:?}" "${API_CA:?}" "${TOKEN_FILE:?}" "${POD_CIDR:?}"
: "${STATE_DIR:?}" "${ZABBIX_HOST:?}" "${SENDER_CONFIG:?}"
# Dedicated configuration only. Reject includes and unencrypted transport.
awk -F= '
  /^[[:space:]]*Include[[:space:]]*=/ { exit 1 }
  /^[[:space:]]*TLSConnect[[:space:]]*=/ { count++; valid = ($2 ~ /^[[:space:]]*(cert|psk)[[:space:]]*$/) }
  END { if (count != 1 || !valid) exit 1 }
' "$SENDER_CONFIG"
rc=0
result="$(timeout --kill-after=2s 50s vault-tls-guardian \
  -ca "$VAULT_CA" -api "$API_ORIGIN" -api-ca "$API_CA" \
  -token-file "$TOKEN_FILE" -pod-cidr "$POD_CIDR" -state "$STATE_DIR")" || rc=$?
# Preserve alerts and UNKNOWN. Reject missing, non-automatic or malformed reports.
jq -es 'length == 1 and (.[0] | .schema == 2 and .mode == "monitor"
  and (.acquisition == "OK" or .acquisition == "UNKNOWN")
  and (.members | length == 3))' <<< "$result" >/dev/null
timeout --kill-after=2s 10s zabbix_sender -c "$SENDER_CONFIG" \
  -s "$ZABBIX_HOST" -k vault.guardian.json -o "$result"
exit "$rc"

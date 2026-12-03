#!/usr/bin/env bash
# assert/tls-renewal — NEO-2-005 / BDR-006 / BDR-007: a renewed leaf certificate is actually
# picked up by the running pod. With trust.reload enabled (the fixture's mode) this is a HOT
# reload, not a roll: the leaf cert/key are whole-Secret *directory* mounts kubelet refreshes in
# place, and the operator runs dbms.security.reloadTLS() on each member over direct Bolt so it
# re-reads the material and serves it on new connections WITHOUT restarting (render/trust +
# domain/formation/reload_tls.go). So the proof here is the inverse of the old subPath/roll test:
#
#   delete leaf Secret -> cert-manager reissues (new serial) -> the pod serves the NEW serial on
#   Bolt, while the StatefulSet does NOT roll (pod UID + tls-checksum annotation unchanged) and
#   status.tlsReloadChecksum advances.
#
# Serial is read from the live Bolt handshake (openssl s_client), not a mounted file path: under
# reload the leaf is a directory mount (…/live/tls.crt), and the served cert is the user-facing
# truth we actually care about.
#
# Inputs: NEO4J_CR_NAME, NEO4J_NAMESPACE, NEO4J_STS_NAME, E2E_CLUSTER_TIMEOUT
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../../../lib/common.sh
source "${SCRIPT_DIR}/../../../lib/common.sh"

NEO4J_NS="${NEO4J_NAMESPACE}"
STS="statefulset/${NEO4J_STS_NAME}"
POD="${NEO4J_STS_NAME}-0"
TIMEOUT_SECS="${E2E_CLUSTER_TIMEOUT:-600}"
CHECKSUM_JSONPATH='{.spec.template.metadata.annotations.neo4j\.com/tls-checksum}'

# This assertion only makes sense for a hot-reload cluster; fail loudly if reused without it.
reload_enabled="$(kubectl get neo4j "${NEO4J_CR_NAME}" -n "${NEO4J_NS}" -o jsonpath='{.spec.trust.reload.enabled}' 2>/dev/null || true)"
[[ "${reload_enabled}" == "true" ]] \
  || die "assert/tls-renewal expects spec.trust.reload.enabled=true (hot reload); got '${reload_enabled}'"

# Serial the pod currently serves on Bolt (new connection each call → reflects a hot reload).
served_serial() {
  kubectl exec -n "${NEO4J_NS}" "${POD}" -c neo4j -- \
    sh -c 'echo | openssl s_client -connect localhost:7687 2>/dev/null | openssl x509 -noout -serial' 2>/dev/null \
    | sed 's/^serial=//'
}
sts_checksum() { kubectl get "${STS}" -n "${NEO4J_NS}" -o jsonpath="${CHECKSUM_JSONPATH}" 2>/dev/null || true; }
pod_uid()      { kubectl get pod "${POD}" -n "${NEO4J_NS}" -o jsonpath='{.metadata.uid}' 2>/dev/null || true; }
reload_sum()   { kubectl get neo4j "${NEO4J_CR_NAME}" -n "${NEO4J_NS}" -o jsonpath='{.status.tlsReloadChecksum}' 2>/dev/null || true; }

# 1. Baseline: the serial the pod serves now, plus the no-roll witnesses.
old_serial="$(served_serial)"
[[ -n "${old_serial}" ]] || die "could not read a served Bolt serial from ${POD} — is bolt TLS up?"
old_checksum="$(sts_checksum)"
old_uid="$(pod_uid)"
old_reload="$(reload_sum)"
[[ -n "${old_uid}" ]] || die "could not read ${POD} uid"
log "baseline: served bolt serial=${old_serial}, pod uid=${old_uid}, tls-checksum=${old_checksum:-<none>}, tlsReloadChecksum=${old_reload:-<none>}"

# 2. Resolve the Secret cert-manager writes for the bolt policy from the operator-owned
#    Certificate (<cr>-bolt-tls), rather than hardcoding the fixture's secretName.
leaf_cert="${NEO4J_CR_NAME}-bolt-tls"
secret="$(kubectl get certificate "${leaf_cert}" -n "${NEO4J_NS}" -o jsonpath='{.spec.secretName}' 2>/dev/null || true)"
[[ -n "${secret}" ]] || die "could not resolve .spec.secretName from Certificate ${leaf_cert}"

# 3. Force renewal: delete the Secret. cert-manager reissues a fresh leaf (new serial + key).
log "deleting bolt leaf Secret ${secret} to force a cert-manager reissue"
kubectl delete secret "${secret}" -n "${NEO4J_NS}" --ignore-not-found

# 4. The authoritative check: the pod serves a NEW serial without a restart. The operator hot-
#    reloads once cert-manager has repopulated the Secret, so retry until the served serial moves.
log "waiting up to ${TIMEOUT_SECS}s for ${POD} to serve a new serial via dbms.security.reloadTLS()"
new_serial="${old_serial}"
deadline=$((SECONDS + TIMEOUT_SECS))
while [[ "${SECONDS}" -lt "${deadline}" ]]; do
  cur="$(served_serial)"
  [[ -n "${cur}" && "${cur}" != "${old_serial}" ]] && { new_serial="${cur}"; break; }
  sleep 5
done
[[ "${new_serial}" != "${old_serial}" ]] \
  || die "served serial unchanged (${old_serial}) within ${TIMEOUT_SECS}s — operator did not hot-reload the reissued leaf"
log "served serial changed: ${old_serial} -> ${new_serial}"

# 5. And it must have been HOT: no roll. The pod was never recreated (same uid) and the operator
#    never stamped a new restart checksum (same tls-checksum). This is the whole point of BDR-007.
new_uid="$(pod_uid)"
[[ "${new_uid}" == "${old_uid}" ]] \
  || die "${POD} was recreated (uid ${old_uid} -> ${new_uid}) — the leaf renewal rolled the pod instead of hot-reloading"
new_checksum="$(sts_checksum)"
[[ "${new_checksum}" == "${old_checksum}" ]] \
  || die "tls-checksum changed (${old_checksum} -> ${new_checksum}) — a renewal must not re-stamp the restart checksum under trust.reload"

# 6. Operator-side corroboration: it recorded driving the new material onto every member.
new_reload="$(reload_sum)"
[[ -n "${new_reload}" && "${new_reload}" != "${old_reload}" ]] \
  || log "WARN: status.tlsReloadChecksum did not advance (${old_reload:-<none>} -> ${new_reload:-<none>}); served serial moved so reload happened, but the status write did not land"

log "leaf renewed and HOT-reloaded: served serial ${old_serial} -> ${new_serial}, no roll (uid + tls-checksum unchanged), tlsReloadChecksum=${new_reload:-<none>} (NEO-2-005 / BDR-007)"

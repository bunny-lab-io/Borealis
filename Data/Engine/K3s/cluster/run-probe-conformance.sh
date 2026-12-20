#!/usr/bin/env bash
set -o errexit
set -o nounset
set -o pipefail

result_file="${BOREALIS_K3S_PROBE_CONFORMANCE_FILE:-/etc/rancher/k3s/borealis-probe-conformance.json}"
kubectl=(k3s kubectl)
trial_count=10
namespace=""

printf 'Running K3s cluster probe conformance (%s trials)...\n' "${trial_count}"

# Qualify Borealis mitigation for Kubernetes issue 141155. Kubelet may schedule
# replacement liveness early, so configured liveness delay must reset on restart
# and remain longer than startup's complete failure budget.
version="$(k3s --version | awk 'NR == 1 {print $3}')"
[[ "${version}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+\+k3s[0-9]+$ ]] || {
  printf 'Cluster mode requires stable K3s release; saw %s.\n' "${version}" >&2
  exit 1
}
node_name="$(hostname -s | tr '[:upper:]' '[:lower:]')"
"${kubectl[@]}" get "node/${node_name}" >/dev/null

install -d -m 0700 "$(dirname -- "${result_file}")"
find "$(dirname -- "${result_file}")" -maxdepth 1 -type f -name "$(basename -- "${result_file}")" -delete

cleanup() {
  if [[ -n "${namespace}" ]]; then
    "${kubectl[@]}" delete namespace "${namespace}" --ignore-not-found=true --wait=false >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

fail_trial() {
  local message="$1"
  printf 'K3s probe conformance failed on trial %s/%s: %s Cluster mode remains disabled.\n' "${trial}" "${trial_count}" "${message}" >&2
  if [[ -n "${events:-}" ]]; then
    printf 'Observed probe events:\n%s\n' "${events}" >&2
  fi
  exit 1
}

for ((trial = 1; trial <= trial_count; trial++)); do
  namespace="borealis-probe-conformance-$$-${trial}"
  events=""
  "${kubectl[@]}" create namespace "${namespace}" >/dev/null
  sed "s|__BOREALIS_CONFORMANCE_NODE__|${node_name}|g" <<'EOF' | "${kubectl[@]}" -n "${namespace}" apply -f - >/dev/null
apiVersion: v1
kind: Pod
metadata:
  name: startup-restart-conformance
spec:
  nodeName: __BOREALIS_CONFORMANCE_NODE__
  restartPolicy: Always
  terminationGracePeriodSeconds: 2
  volumes:
    - name: state
      emptyDir: {}
  containers:
    - name: probe
      image: registry.k8s.io/e2e-test-images/busybox@sha256:a9155b13325b2abef48e71de77bb8ac015412a566829f621d06bfae5c699b1b9
      command: [sh, -c]
      args:
        - |
          instance=initial
          if test -f /state/recorded; then
            # Expose the previous two instances' evidence even to a late reader.
            instance=observer
            cat /state/recorded || exit 1
          elif test -f /state/container-seen; then
            instance=replacement
          else
            touch /state/container-seen
          fi
          echo "$instance" > /state/instance
          printf '%s %s container-started\n' "$(date -u +%FT%TZ)" "$instance" >> /state/events
          on_term() {
            printf '%s %s received-SIGTERM\n' "$(date -u +%FT%TZ)" "$instance" >> /state/events
            if test "$instance" = replacement; then
              cp /state/events /state/recorded || exit 1
            fi
            exit 0
          }
          trap on_term TERM
          sleep 3600 &
          wait $!
      volumeMounts:
        - name: state
          mountPath: /state
      startupProbe:
        exec:
          command:
            - sh
            - -c
            - |
              instance="$(cat /state/instance)"
              result=failure
              case "$instance" in initial|observer) result=success ;; esac
              printf '%s %s startup-probe:%s\n' "$(date -u +%FT%TZ)" "$instance" "$result" >> /state/events
              test "$result" = success
        periodSeconds: 1
        failureThreshold: 5
      livenessProbe:
        exec:
          command:
            - sh
            - -c
            - |
              instance="$(cat /state/instance)"
              result=success
              if test "$instance" = initial && test -f /state/fail-liveness; then
                result=failure
              fi
              printf '%s %s liveness-probe:%s\n' "$(date -u +%FT%TZ)" "$instance" "$result" >> /state/events
              test "$result" = success
        periodSeconds: 1
        initialDelaySeconds: 8
        failureThreshold: 1
EOF

  pod="startup-restart-conformance"
  "${kubectl[@]}" -n "${namespace}" wait "pod/${pod}" \
    --for=jsonpath='{.status.containerStatuses[0].started}'=true \
    --timeout=120s >/dev/null
  sleep 2

  first_id="$("${kubectl[@]}" -n "${namespace}" get pod "${pod}" -o jsonpath='{.status.containerStatuses[0].containerID}')"
  [[ -n "${first_id}" ]] || fail_trial "missing initial container identity."
  "${kubectl[@]}" -n "${namespace}" exec "${pod}" -- touch /state/fail-liveness >/dev/null

  # Liveness restarts the initial instance. Five failed startup checks then
  # stop the replacement. Wait for the evidence reader instead of racing
  # that second stop with exec. Never accept an additional restart.
  "${kubectl[@]}" -n "${namespace}" wait "pod/${pod}" \
    --for=jsonpath='{.status.containerStatuses[0].restartCount}'=2 \
    --timeout=120s >/dev/null || fail_trial "replacement did not complete its startup budget."
  "${kubectl[@]}" -n "${namespace}" wait "pod/${pod}" \
    --for=jsonpath='{.status.containerStatuses[0].started}'=true \
    --timeout=120s >/dev/null || fail_trial "evidence reader did not start."
  events="$("${kubectl[@]}" -n "${namespace}" logs "${pod}")" || fail_trial "cannot read startup evidence."
  status="$("${kubectl[@]}" -n "${namespace}" get pod "${pod}" -o jsonpath='{.status.containerStatuses[0].restartCount}{" "}{.status.containerStatuses[0].containerID}')"
  read -r restart_count observer_id <<<"${status}"
  [[ "${restart_count}" == 2 && -n "${observer_id}" && "${observer_id}" != "${first_id}" ]] || fail_trial "unexpected restart count or container identity."
  awk '
    NF != 3 { exit 1 }
    { event = $2 " " $3 }
    n == 0 && event == "initial container-started" { n++; next }
    n == 1 && event == "initial startup-probe:success" { n++; next }
    n == 2 && event == "initial liveness-probe:success" { next }
    n == 2 && event == "initial liveness-probe:failure" { n++; next }
    n == 3 && event == "initial received-SIGTERM" { n++; next }
    n == 4 && event == "replacement container-started" { n++; next }
    n >= 5 && n < 10 && event == "replacement startup-probe:failure" { n++; next }
    n == 10 && event == "replacement received-SIGTERM" { n++; next }
    { exit 1 }
    END { if (n != 11) exit 1 }
  ' <<<"${events}" || fail_trial "invalid startup sequence or premature replacement liveness-probe: activity."

  "${kubectl[@]}" delete namespace "${namespace}" --wait=false >/dev/null
  namespace=""
done

temp_result="$(mktemp)"
printf '{"id":"pod-restart-policy-liveness-delay-guard-v1","status":"passed","k3s_version":"%s","trials":%s,"tested_at":"%s"}\n' "${version}" "${trial_count}" "$(date -u +%FT%TZ)" > "${temp_result}"
install -m 0600 "${temp_result}" "${result_file}"
find "$(dirname -- "${temp_result}")" -maxdepth 1 -type f -name "$(basename -- "${temp_result}")" -delete
printf 'Borealis guarded startup/liveness restart conformance passed %s consecutive trials for %s.\n' "${trial_count}" "${version}"

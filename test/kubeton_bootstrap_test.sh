#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
kubeton="$repo_root/charts/ton-k8s-operator/kubeton"
test_dir="$(mktemp -d)"
trap 'rm -rf "$test_dir"' EXIT
export KUBETON_LAUNCH_LOGS_ENABLED=false

fail() { echo "FAIL: $*" >&2; exit 1; }
assert_contains() { grep -Fq -- "$1" "$2" || fail "missing '$1' in $2"; }
assert_absent() { ! grep -Fq -- "$1" "$2" || fail "unexpected '$1' in $2"; }
assert_failure() {
  local rc=0
  # Deliberately invoke under a conditional: Bash must not hide a failed
  # bootstrap step when a launch wrapper or caller disables errexit.
  if "$@"; then fail "unexpected success: $*"; else rc=$?; fi
  [[ "$rc" == 23 ]] || fail "expected exit 23, got $rc: $*"
}

"$kubeton" help >"$test_dir/help.out"
assert_absent 'bootstrap-baremetal' "$test_dir/help.out"

for failed_step in none host-prereqs longhorn engine-execution crypto storage-class vault init transit; do
  (
    source "$kubeton"
    require_bin() { :; }
    calls="$test_dir/stack-${failed_step}.calls"
    : >"$calls"
    step() {
      printf '%s\n' "$1" >>"$calls"
      [[ "$failed_step" != "$1" ]] || return 23
    }
    ensure_gke_longhorn_prerequisites() { step host-prereqs; }
    ensure_longhorn_installed() { step longhorn; }
    ensure_gke_longhorn_engine_execution() { step engine-execution; }
    ensure_longhorn_crypto_secret() { step crypto; }
    ensure_encrypted_storage_class() { step storage-class; }
    ensure_vault_installed() { [[ "$1" == longhorn ]] || fail 'wrong Vault class'; step vault; }
    initialize_and_unseal_vault() { step init || return $?; printf test-root-token; }
    configure_vault_for_ton() { [[ "$1" == test-root-token ]] || fail 'wrong token'; step transit; }
    if [[ "$failed_step" == none ]]; then
      if ! ensure_baremetal_stack; then fail 'healthy bootstrap failed'; fi
      expected=$'host-prereqs\nlonghorn\nengine-execution\ncrypto\nstorage-class\nvault\ninit\ntransit'
    else
      assert_failure ensure_baremetal_stack
      expected="$(printf '%s\n' host-prereqs longhorn engine-execution crypto storage-class vault init transit | sed "/^${failed_step}$/q")"
    fi
    [[ "$(cat "$calls")" == "$expected" ]] || fail "bootstrap continued past ${failed_step}"
  )
done

(
  source "$kubeton"
  cluster_is_baremetal() { return 1; }
  cluster_is_k3d() { return 1; }
  AUTO_BAREMETAL_BOOTSTRAP=true
  FORCE_BAREMETAL_BOOTSTRAP=false
  if should_bootstrap_baremetal; then fail 'cloud bootstrapped without force'; fi
  FORCE_BAREMETAL_BOOTSTRAP=true
  should_bootstrap_baremetal || fail 'force did not enable cloud bootstrap'
  AUTO_BAREMETAL_BOOTSTRAP=false
  if should_bootstrap_baremetal; then fail 'force overrode disabled auto bootstrap'; fi
  ensure_baremetal_stack() { return 23; }
  assert_failure ensure_auto_bootstrap_stack
  cluster_is_k3d() { return 0; }
  ensure_localdev_stack() { return 23; }
  assert_failure ensure_auto_bootstrap_stack
)

for bootstrap_rc in 0 23; do
  (
    source "$kubeton"
    require_bin() { :; }
    cluster_is_baremetal() { return 1; }
    cluster_is_k3d() { return 1; }
    FORCE_BAREMETAL_BOOTSTRAP=true
    resolve_ton_replicas_for_node_check() { printf 3; }
    prepare_node_prerequisites_for_workload() { [[ "$*" == '3 true' ]] || fail 'wrong preflight'; }
    ensure_auto_bootstrap_stack() { return "$bootstrap_rc"; }
    if [[ "$bootstrap_rc" == 0 ]]; then
      run_bootstrap_baremetal >"$test_dir/bootstrap.out"
      assert_contains '[bootstrap] Completed.' "$test_dir/bootstrap.out"
    else
      assert_failure run_bootstrap_baremetal >"$test_dir/bootstrap-failed.out"
      assert_absent '[bootstrap] Completed.' "$test_dir/bootstrap-failed.out"
    fi
  )
done

(
  source "$kubeton"
  require_bin() { :; }
  resolve_ton_replicas_from_values_file() { printf 3; }
  FORCE_BAREMETAL_BOOTSTRAP=true
  AUTO_BAREMETAL_BOOTSTRAP=true
  KUBETON_START_VICTORIA_LOGS_ENABLED=false
  prepare_node_prerequisites_for_workload() { :; }
  fleet_has_stop_annotations() { return 1; }
  ensure_ton_storage_class_available() { :; }
  append_ton_storage_overrides() { :; }
  should_use_sequential_ton_start() { return 1; }
  ensure_start_victoria_logs_buffering_collector() { :; }
  ensure_auto_bootstrap_stack() { return 23; }
  append_baremetal_key_overrides() { fail 'start continued after failed bootstrap'; }
  if run_start >"$test_dir/start-failed.out" 2>&1; then fail 'start hid bootstrap failure'; fi
  assert_absent 'start continued' "$test_dir/start-failed.out"
)

(
  source "$kubeton"
  require_bin() { :; }
  FORCE_BAREMETAL_BOOTSTRAP=true
  run_node_prerequisite_check_readonly() { :; }
  ensure_tonnode_crd_schema() { :; }
  append_helm_force_conflicts_if_supported() { :; }
  resolve_operator_controller_deployment_name() { printf ton-k8s-operator-controller-manager; }
  ensure_auto_bootstrap_stack() { fail 'install must remain operator-only'; }
  helm() {
    [[ "$*" != *'status'* ]] || return 1
    [[ "$*" == *'upgrade --install'* && "$*" != *longhorn* && "$*" != *vault* ]] || fail 'unexpected Helm install'
  }
  kubectl() { [[ "$*" == *'rollout status deployment/ton-k8s-operator-controller-manager'* ]] || fail 'unexpected install kubectl'; }
  run_install >"$test_dir/install.out"
  assert_contains 'Operator-only install' "$test_dir/install.out"
  assert_contains "'kubeton start' handles Longhorn/Vault bootstrap" "$test_dir/install.out"
  assert_contains 'an install-only prefix does not carry over' "$test_dir/install.out"
)

for failed_rollout in longhorn-manager longhorn-csi-plugin csi-attacher multipath; do
  (
    source "$kubeton"
    storage_class_provisioner() { printf driver.longhorn.io; }
    list_longhorn_csi_node_names() { printf node-1; }
    verify_longhorn_multipathd_safe() { [[ "$failed_rollout" != multipath ]] || return 23; }
    kubectl() {
      if [[ "$*" == *'rollout status'* && "$*" == *"/${failed_rollout} "* ]]; then return 23; fi
      if [[ "$*" == *jsonpath* ]]; then printf 1; fi
    }
    assert_failure wait_longhorn_storage_ready longhorn 30 >"$test_dir/readiness-${failed_rollout}.out"
  )
done

for failed_check in wait multipath; do
  (
    source "$kubeton"
    require_bin() { :; }
    LONGHORN_NODE_SELECTOR=''
    recover_stuck_longhorn_namespace() { :; }
    ensure_namespace_not_terminating() { :; }
    longhorn_release_status() { printf deployed; }
    longhorn_storage_ready_quick() { :; }
    apply_longhorn_post_start_settings() { :; }
    ensure_longhorn_daemonsets_constrained() { :; }
    wait_longhorn_storage_ready() { [[ "$failed_check" != wait ]] || return 23; }
    verify_longhorn_multipathd_safe() { [[ "$failed_check" != multipath ]] || return 23; }
    assert_failure ensure_longhorn_installed >"$test_dir/longhorn-${failed_check}.out"
    assert_absent 'CSI/storage are Ready; skipping Helm upgrade' "$test_dir/longhorn-${failed_check}.out"
  )
done

# Exercise the multipath gate on the bootstrap path. The Longhorn controller can
# keep reporting its previous observation after the host confirms remediation.
for multipath_case in default-off healthy repaired repair-failed interactive-approved interactive-declined unknown-reason scope-missing query-failed; do
  (
    source "$kubeton"
    require_bin() { :; }
    LONGHORN_NODE_SELECTOR="storage=ton"
    KUBETON_FAIL_ON_LONGHORN_MULTIPATHD=true
    KUBETON_AUTO_FIX_LONGHORN_MULTIPATHD=true
    KUBETON_PROMPT_LONGHORN_MULTIPATHD=true
    if [[ "$multipath_case" == default-off ]]; then
      KUBETON_AUTO_FIX_LONGHORN_MULTIPATHD=false
      KUBETON_PROMPT_LONGHORN_MULTIPATHD=false
    elif [[ "$multipath_case" == interactive-* ]]; then
      KUBETON_AUTO_FIX_LONGHORN_MULTIPATHD=false
    fi
    if [[ "$multipath_case" == scope-missing ]]; then
      LONGHORN_NODE_SELECTOR=''
    fi
    events="$test_dir/multipath-${multipath_case}.events"
    output="$test_dir/multipath-${multipath_case}.out"
    : >"$events"
    kubectl() { fail "unexpected kubectl command: $*"; }
    list_schedulable_nodes_by_selector() {
      [[ "$*" == 'storage=ton' ]] || fail "wrong storage selector: $*"
      printf 'worker-a\nworker-b\nworker-c\n'
    }
    report_multipath() { printf '%s\037%s\037%s\037%s\n' "$1" "$2" "$3" "$4"; }
    list_longhorn_multipathd_conditions() {
      printf 'check\n' >>"$events"
      if [[ "$multipath_case" == query-failed ]]; then
        return 1
      fi
      report_multipath off-scope False MultipathdIsRunning 'Unrelated storage worker'
      report_multipath worker-b True '' 'Multipath is inactive'
      if [[ "$multipath_case" == interactive-* ]]; then
        report_multipath worker-c False MultipathdIsRunning 'Multipath is active'
      fi
      if [[ "$multipath_case" == healthy ]]; then
        report_multipath worker-a True '' 'Multipath is inactive'
      elif [[ "$multipath_case" == unknown-reason ]]; then
        report_multipath worker-a False UnknownCondition 'Unrecognized blocker'
      else
        report_multipath worker-a False MultipathdIsRunning 'Multipath is active'
      fi
    }
    confirm_longhorn_multipathd_repair() {
      printf 'prompt %s\n' "$*" >>"$events"
      [[ "$multipath_case" == interactive-approved ]]
    }
    repair_longhorn_multipathd_on_node() {
      printf 'repair %s\n' "$1" >>"$events"
      [[ "$multipath_case" != repair-failed ]]
    }
    ensure_gke_longhorn_prerequisites() { :; }
    ensure_longhorn_installed() { verify_longhorn_multipathd_safe; }
    ensure_gke_longhorn_engine_execution() { :; }
    ensure_longhorn_crypto_secret() { :; }
    ensure_encrypted_storage_class() { :; }
    ensure_vault_installed() {
      verify_longhorn_multipathd_safe || return 1
      printf 'vault\n' >>"$events"
    }
    initialize_and_unseal_vault() { printf 'test-root-token'; }
    configure_vault_for_ton() { [[ "$1" == test-root-token ]]; }

    case "$multipath_case" in
      healthy|repaired|interactive-approved)
        ensure_baremetal_stack >"$output" 2>&1 || { cat "$output" >&2; fail "$multipath_case bootstrap failed"; }
        assert_contains vault "$events"
        ;;
      *)
        if ensure_baremetal_stack >"$output" 2>&1; then fail "$multipath_case erroneously continued"; fi
        assert_absent vault "$events"
        ;;
    esac
    case "$multipath_case" in
      repaired)
        [[ "$(grep -Fxc 'repair worker-a' "$events")" == 1 ]] ||
          { cat "$events" >&2; fail 'bootstrap did not reuse the successful host verification'; }
        ;;
      repair-failed)
        assert_contains 'repair worker-a' "$events"
        ;;
      default-off)
        assert_absent repair "$events"
        assert_contains 'KUBETON_AUTO_FIX_LONGHORN_MULTIPATHD=true ./kubeton start' "$output"
        assert_contains "sudo /bin/sh <<'KUBETON_MULTIPATHD_FIX'" "$output"
        assert_contains 'rerun ./kubeton start' "$output"
        ;;
      interactive-approved)
        [[ "$(grep -Fc 'prompt ' "$events")" == 1 ]] || fail 'expected exactly one host repair prompt'
        assert_contains 'prompt worker-c worker-a' "$events"
        [[ "$(grep -Fxc 'repair worker-a' "$events")" == 1 ]] || fail 'worker-a was not repaired exactly once'
        [[ "$(grep -Fxc 'repair worker-c' "$events")" == 1 ]] || fail 'worker-c was not repaired exactly once'
        ;;
      interactive-declined)
        assert_contains 'prompt worker-c worker-a' "$events"
        assert_absent repair "$events"
        assert_contains "sudo /bin/sh <<'KUBETON_MULTIPATHD_FIX'" "$output"
        assert_contains 'rerun ./kubeton start' "$output"
        ;;
      *)
        assert_absent repair "$events"
        ;;
    esac
    if [[ "$multipath_case" != interactive-* ]]; then
      assert_absent prompt "$events"
    fi
    assert_absent 'repair off-scope' "$events"
    assert_absent 'repair worker-b' "$events"
  )
done

# The launch wrapper backgrounds the bootstrap command with redirected streams.
# Verify the prompt still reaches the controlling terminal and only runs with
# terminal input, using mocked workers and no Kubernetes requests.
cat >"$test_dir/multipath-launch.sh" <<'MOCK'
source "$1"
KUBETON_LAUNCH_LOGS_ENABLED=true
KUBETON_LAUNCH_LOG_ROOT="$2"
KUBETON_FAIL_ON_LONGHORN_MULTIPATHD=true
KUBETON_AUTO_FIX_LONGHORN_MULTIPATHD=false
LONGHORN_NODE_SELECTOR='storage=ton'
kubectl() { return 1; }
resolve_tonnode_namespace_from_values() { printf test-ton; }
resolve_tonnode_name_from_values() { printf test-tonnode; }
resolve_ton_replicas_from_values_file() { printf 2; }
launch_session_start_watchers() { :; }
launch_session_stop_watchers() { :; }
launch_session_snapshot() { :; }
list_schedulable_nodes_by_selector() { printf 'worker-a\nworker-b\n'; }
list_longhorn_multipathd_conditions() {
  printf '%s\037False\037MultipathdIsRunning\037Multipath is active\n' worker-a worker-b
}
repair_longhorn_multipathd_on_node() { echo "mock repair $1"; }
if [[ "$3" == pipe ]]; then
  run_with_launch_session start verify_longhorn_multipathd_safe <<<yes
else
  run_with_launch_session start verify_longhorn_multipathd_safe
fi
MOCK
python3 - "$kubeton" "$test_dir" <<'PY'
import errno
import os
import pty
import select
import signal
import sys
import time

kubeton, test_dir = sys.argv[1:]
for mode, answer in (("approve", b"yes\n"), ("default-no", b"\n"), ("pipe", b"\n")):
    pid, terminal = pty.fork()
    if not pid:
        os.execlp("bash", "bash", f"{test_dir}/multipath-launch.sh", kubeton, f"{test_dir}/{mode}", mode)
    output = b""
    prompt_seen = False
    deadline = time.monotonic() + 10
    try:
        while select.select([terminal], [], [], max(0, deadline - time.monotonic()))[0]:
            try:
                data = os.read(terminal, 4096)
            except OSError as error:
                if error.errno != errno.EIO:
                    raise
                break
            if not data:
                break
            output += data
            if not prompt_seen and b"[y/N]" in output:
                prompt_seen = True
                os.write(terminal, answer)
        else:
            os.killpg(pid, signal.SIGKILL)
            os.waitpid(pid, 0)
            raise AssertionError(f"{mode} timed out: {output!r}")
        _, status = os.waitpid(pid, 0)
    finally:
        os.close(terminal)

    assert prompt_seen == (mode != "pipe"), (mode, output)
    assert os.waitstatus_to_exitcode(status) == (0 if mode == "approve" else 1), (mode, output)
    if mode == "approve":
        assert output.count(b"mock repair worker-a") == output.count(b"mock repair worker-b") == 1, output
    else:
        assert b"mock repair" not in output, (mode, output)
        assert b"sudo /bin/sh" in output, (mode, output)
PY

# Run the actual host script against an isolated device inventory and mock
# systemd. Each failure case must leave the real worker OS untouched.
(
  source "$kubeton"
  host_dir="$test_dir/multipath-host"
  mkdir -p "$host_dir/bin"
  build_longhorn_multipathd_host_script |
    sed -e '/^PATH=/d' -e "s@/sys/block@$host_dir/sys-block@g" >"$host_dir/remediate.sh"
  cat >"$host_dir/bin/systemctl" <<'MOCK'
#!/bin/sh
case "$*" in
  'show --property=LoadState --value multipathd.socket'|'show --property=LoadState --value multipathd.service')
    printf 'loaded\n' ;;
  'mask --now multipathd.socket'|'mask --now multipathd.service')
    printf '%s\n' "$*" >>"$TEST_HOST_EVENTS"
    [ "$TEST_HOST_CASE" != systemctl-failed ] ;;
  'show --property=ActiveState --value multipathd.socket'|'show --property=ActiveState --value multipathd.service')
    printf 'inactive\n' ;;
  'show --property=UnitFileState --value multipathd.socket'|'show --property=UnitFileState --value multipathd.service')
    printf 'masked\n' ;;
  *) exit 90 ;;
esac
MOCK
  cat >"$host_dir/bin/dmsetup" <<'MOCK'
#!/bin/sh
[ "$*" = 'table --target multipath' ] || exit 90
if [ "$TEST_HOST_CASE" = dm-target ]; then
  printf 'mapped-volume: 0 4096 multipath 0\n'
fi
MOCK
  cat >"$host_dir/bin/pgrep" <<'MOCK'
#!/bin/sh
[ "$*" = '-x multipathd' ] || exit 90
[ "$TEST_HOST_CASE" = running-process ]
MOCK
  chmod +x "$host_dir/bin/"*

  for host_case in healthy active-map partition-map missing-uuid dm-target running-process systemctl-failed; do
    rm -rf "$host_dir/sys-block"
    mkdir -p "$host_dir/sys-block/dm-0/dm"
    case "$host_case" in
      active-map) printf '%s\n' 'mpath-36000000' >"$host_dir/sys-block/dm-0/dm/uuid" ;;
      partition-map) printf '%s\n' 'part1-mpath-36000000' >"$host_dir/sys-block/dm-0/dm/uuid" ;;
      missing-uuid) : ;;
      *) printf '%s\n' 'LVM-synthetic' >"$host_dir/sys-block/dm-0/dm/uuid" ;;
    esac
    host_events="$host_dir/$host_case.events"
    host_output="$host_dir/$host_case.out"
    : >"$host_events"
    if PATH="$host_dir/bin:$PATH" TEST_HOST_CASE="$host_case" TEST_HOST_EVENTS="$host_events" \
      /bin/sh "$host_dir/remediate.sh" >"$host_output" 2>&1; then
      [[ "$host_case" == healthy ]] || fail "host workaround erroneously succeeded: $host_case"
      [[ "$(cat "$host_events")" == $'mask --now multipathd.socket\nmask --now multipathd.service' ]] ||
        fail 'host workaround did not mask both systemd units'
    else
      [[ "$host_case" != healthy ]] || { cat "$host_output" >&2; fail 'host workaround failed on a safe device inventory'; }
      case "$host_case" in
        active-map|partition-map|missing-uuid|dm-target)
          [[ ! -s "$host_events" ]] || fail "host workaround changed systemd with an unsafe inventory: $host_case"
          ;;
      esac
    fi
  done
)

for pod_case in Succeeded Failed; do
  (
    source "$kubeton"
    manifest="$test_dir/multipath-$pod_case.yaml"
    pod_events="$test_dir/multipath-$pod_case.events"
    kubectl() {
      [[ "$1" == --request-timeout=* && "$2" == -n && "$3" == "$LONGHORN_NAMESPACE" ]] ||
        fail "unexpected repair request scope: $*"
      shift 3
      printf '%s\n' "$1" >>"$pod_events"
      case "$1" in
        create) [[ "$*" == 'create -f -' ]] || fail "unexpected repair create: $*"; cat >"$manifest" ;;
        get|logs|delete)
          local expected_pod
          expected_pod="$(sed -n 's/^  name: //p' "$manifest")"
          if [[ "$1" == logs ]]; then
            [[ "$2" == "$expected_pod" ]] || fail "read evidence for wrong Pod: $*"
          else
            [[ "$2" == pod && "$3" == "$expected_pod" ]] || fail "used wrong repair Pod: $*"
          fi
          if [[ "$1" == get ]]; then printf '%s' "$pod_case"; fi
          ;;
        *) fail "unexpected repair request: $*" ;;
      esac
    }
    result=0
    repair_longhorn_multipathd_on_node worker-a >"$test_dir/multipath-pod-$pod_case.out" 2>&1 || result=$?
    if [[ "$pod_case" == Succeeded ]]; then
      [[ "$result" == 0 ]] || fail 'successful repair Pod blocked bootstrap'
    else
      [[ "$result" != 0 ]] || fail 'failed repair Pod was accepted'
    fi
    [[ "$(cat "$pod_events")" == $'create\nget\nlogs\ndelete' ]] ||
      fail "repair helper did not collect evidence and clean up: $pod_case"
    assert_contains 'nodeName: "worker-a"' "$manifest"
    assert_contains 'automountServiceAccountToken: false' "$manifest"
    assert_contains 'activeDeadlineSeconds: 120' "$manifest"
  )
done

# Missing host tools can fail the very first Helm install, leaving no deployed
# revision. Once dependencies are ready, retry that release without deleting it.
(
  source "$kubeton"
  require_bin() { :; }
  LONGHORN_NODE_SELECTOR=''
  recover_stuck_longhorn_namespace() { :; }
  ensure_namespace_not_terminating() { :; }
  longhorn_release_status() { printf failed; }
  repair_stale_longhorn_release() { fail 'failed install was destructively reset'; }
  ensure_helm_repo() { :; }
  run_with_namespace_progress() { shift 2; "$@"; }
  apply_longhorn_post_start_settings() { :; }
  ensure_longhorn_daemonsets_constrained() { :; }
  wait_longhorn_storage_ready() { :; }
  helm() { printf '%s\n' "$*" >>"$test_dir/failed-install-helm.calls"; }
  ensure_longhorn_installed >"$test_dir/failed-install-retry.out"
  assert_contains 'upgrade --install' "$test_dir/failed-install-helm.calls"
  assert_absent 'uninstall' "$test_dir/failed-install-helm.calls"
  assert_contains 'Retrying failed Longhorn release in place' "$test_dir/failed-install-retry.out"
)

(
  source "$kubeton"
  require_bin() { :; }
  LONGHORN_NODE_SELECTOR=''
  ensure_namespace_not_terminating() { :; }
  ensure_helm_repo() { :; }
  helm() { :; }
  cluster_is_k3d() { return 1; }
  storage_class_is_longhorn() { return 0; }
  wait_longhorn_storage_ready() { return 23; }
  run_vault_helm_install() { fail 'Vault Helm started before storage was ready'; }
  assert_failure ensure_vault_installed longhorn >"$test_dir/vault-storage-failed.out"
)

for failed_op in none init secret-write unseal status; do
  (
    source "$kubeton"
    vault_status_with_retry() {
      [[ "$failed_op" != status ]] || return 23
      printf 'Initialized false\nSealed true\n'
    }
    vault_exec() {
      case "$*" in
        *'operator init'*)
          [[ "$failed_op" != init ]] || return 23
          printf 'Unseal Key 1: test-key\nInitial Root Token: test-token\n'
          ;;
        *'operator unseal'*) [[ "$failed_op" != unseal ]] || return 23 ;;
        *) fail "unexpected Vault command $*" ;;
      esac
    }
    kubectl() {
      case "$*" in
        'apply -f -') cat >/dev/null; [[ "$failed_op" != secret-write ]] || return 23 ;;
        *'create secret'*) printf 'kind: Secret\n' ;;
        *'data.unseal_key'*) printf test-key | base64 ;;
        *'data.root_token'*) printf test-token | base64 ;;
        *'get secret'*) : ;;
        *) fail "unexpected kubectl command $*" ;;
      esac
    }
    if [[ "$failed_op" == none ]]; then
      token="$(initialize_and_unseal_vault)" || fail 'healthy init/unseal failed'
      [[ "$token" == test-token ]] || fail 'incorrect init token output'
    else
      # A command substitution is another context where errexit cannot be
      # relied on to propagate failed Secret writes or unseal commands.
      rc=0
      if token="$(initialize_and_unseal_vault)"; then fail "Vault hid ${failed_op} failure"; else rc=$?; fi
      [[ "$rc" == 23 || "$failed_op" == status && "$rc" == 1 ]] || fail "wrong Vault failure status: $rc"
      [[ -z "$token" ]] || fail 'failed init/unseal returned a usable token'
    fi
  ) 2>"$test_dir/vault-init-${failed_op}.err"
done

(
  source "$kubeton"
  TON_NAMESPACE=custom-ton
  TON_VAULT_CREDS_SECRET=custom-vault-credentials
  verify_vault_data_path_writable() { :; }
  ensure_namespace() { [[ "$1" == custom-ton ]]; }
  vault_exec() {
    if [[ "$*" == *'vault token create'* ]]; then printf test-ton-token; fi
  }
  kubectl() {
    case "$*" in
      '-n custom-ton create secret generic custom-vault-credentials '*--from-literal=VAULT_TOKEN=test-ton-token*)
        printf 'kind: Secret\n'
        ;;
      'label --local -f - app.kubernetes.io/managed-by=kubeton -o yaml')
        cat
        printf 'metadata:\n  labels:\n    app.kubernetes.io/managed-by: kubeton\n'
        ;;
      '-n custom-ton apply -f -') cat >"$test_dir/ton-vault-credentials.yaml" ;;
      *) fail 'unexpected TON Vault credential command' ;;
    esac
  }
  configure_vault_for_ton test-root-token
  assert_contains 'app.kubernetes.io/managed-by: kubeton' "$test_dir/ton-vault-credentials.yaml"
)

(
  source "$kubeton"
  require_bin() { :; }
  kubectl() { [[ "$*" != *'create secret'* ]] || fail 'created a Secret after RNG failure'; return 1; }
  openssl() { return 23; }
  assert_failure ensure_longhorn_crypto_secret >"$test_dir/rng-failed.out"
)

echo 'kubeton Longhorn/Vault bootstrap regression tests passed.'

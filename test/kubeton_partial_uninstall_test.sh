#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
test_dir="$(mktemp -d)"
trap 'rm -rf "$test_dir"' EXIT

for mode in absent deployed failed-upgrade helm-read-error crd-read-error crd-delete-error scale-error wait-error; do
  bash -euo pipefail -c '
    source "$1"
    mode="$2" events="$3"
    : >"$events"
    rows=()
    run_stop_without_backup() {
      echo helm-upgrade >>"$events"
      [[ "$mode" != failed-upgrade ]]
    }
    clear_stopped_metadata_for_statefulset_rows() { :; }
    scale_statefulset_rows_to_zero() { echo scale >>"$events"; [[ "$mode" != scale-error ]]; }
    wait_statefulset_rows_pods_gone() { echo wait >>"$events"; [[ "$mode" != wait-error ]]; }
    helm() {
      [[ "$*" == "list -n ton-k8s-operator-system --deployed --short --filter ^ton-k8s-operator$" ]] || return 91
      [[ "$mode" != helm-read-error ]] || return 1
      case "$mode" in deployed|failed-upgrade) echo ton-k8s-operator ;; esac
    }
    kubectl() {
      echo "$*" >>"$events"
      case "$*" in
        "get crd tonnodes.ton.ton.org --ignore-not-found -o name")
          [[ "$mode" != crd-read-error ]] || return 1
          case "$mode" in deployed|failed-upgrade|crd-delete-error) echo customresourcedefinition/tonnodes.ton.ton.org ;; esac
          ;;
        "delete tonnodes.ton.ton.org --all -A --ignore-not-found") [[ "$mode" != crd-delete-error ]] ;;
        *) return 92 ;;
      esac
    }
    rc=0
    stop_ton_for_destructive_cleanup rows || rc=$?
    case "$mode" in
      absent|deployed|failed-upgrade) [[ "$rc" == 0 ]] ;;
      *) [[ "$rc" != 0 ]] ;;
    esac
    case "$mode" in
      deployed|failed-upgrade) grep -Fxq helm-upgrade "$events" ;;
      *) ! grep -Fxq helm-upgrade "$events" ;;
    esac
    if [[ "$mode" == absent ]]; then
      ! grep -Fq "delete tonnodes" "$events"
    fi
    grep -Fxq scale "$events"
    grep -Fxq wait "$events"
  ' _ "$repo_root/charts/ton-k8s-operator/kubeton" "$mode" "$test_dir/$mode.events" \
    >"$test_dir/$mode.log" 2>&1 || { cat "$test_dir/$mode.log" >&2; exit 1; }
done

# An API read failure must not be mistaken for zero live Pods.
bash -euo pipefail -c '
  source "$1"
  kubectl() { return 1; }
  if wait_statefulset_pods_gone default tonnode; then
    echo "Pod read failure was treated as successful termination" >&2
    exit 1
  fi
' _ "$repo_root/charts/ton-k8s-operator/kubeton" >"$test_dir/pod-read.log" 2>&1

# Repeated storage refusals should produce one summary while preserving the
# incomplete status, the leftover list, and independent API errors.
bash -euo pipefail -c '
  source "$1"
  require_bin() { :; }
  confirm_or_exit() { :; }
  list_ton_statefulsets() { :; }
  stop_ton_for_destructive_cleanup() { :; }
  cleanup_kubectl_debug_pods() { :; }
  cleanup_observability_resources() { :; }
  cleanup_operator_release() { :; }
  cleanup_vault_release() { :; }
  cleanup_native_local_pvs() { :; }
  cleanup_native_local_storage_class() { :; }
  cleanup_encrypted_storage_class() { :; }
  cleanup_longhorn_release() { :; }
  cleanup_kubeton_managed_labeled_resources() { :; }
  cleanup_kubeton_prerequisite_node_labels() { :; }
  verify_uninstall_leftovers() { echo "LocalPathCleanupLedger default/test-cleanup-ledger" >&2; return 1; }
  local_path_pv_host_path() { echo /mnt/ton-work; }
  local_path_pv_matches_claim() { :; }
  local_path_pv_is_provisioned_by_local_path() { return 1; }
  kubectl() {
    case "$*" in
      "get namespace vault "*) echo ns-uid ;;
      "-n vault get pvc data-vault-0 "*) echo live-pvc-uid ;;
      *) echo "unexpected kubectl call: $*" >&2; return 1 ;;
    esac
  }
  delete_ton_pvcs_for_statefulsets() {
    rows=()
    local -a retained_rows=($'"'"'pv-retained\tdefault/ton-work-tonnode-0\tpv-uid\tpvc-uid\tRetain'"'"')
    if append_local_path_exact_cleanup_rows_for_pv pv-native default/ton-work-tonnode-0 rows ||
      delete_recorded_pv_cleanup_targets retained_rows uninstall ||
      recorded_pvc_is_absent_and_unmounted vault/data-vault-0 old-pvc-uid; then
      echo "storage guard unexpectedly allowed cleanup" >&2
      exit 1
    fi
    echo "Error: could not inspect PVC default/unavailable." >&2
    return 1
  }
  delete_stale_ton_pvcs_without_fleet() { delete_ton_pvcs_for_statefulsets; }
  if run_uninstall; then
    echo "uninstall unexpectedly succeeded" >&2
    exit 1
  fi
  # Outside uninstall, the guard still prints its detailed reason.
  recorded_pvc_is_absent_and_unmounted vault/data-vault-0 old-pvc-uid >"$2" 2>&1 && exit 1
  grep -Fq "PVC vault/data-vault-0 exists (UID live-pvc-uid)" "$2"
' _ "$repo_root/charts/ton-k8s-operator/kubeton" "$test_dir/direct-refusal.log" +  >"$test_dir/repeated-storage.log" 2>&1 || { cat "$test_dir/repeated-storage.log" >&2; exit 1; }

test "$(grep -Fc 'some storage cleanup was deferred' "$test_dir/repeated-storage.log")" -eq 1
if grep -Eq 'refusing host cleanup|confirmed-purge authorization|exists \(UID|unexpected' "$test_dir/repeated-storage.log"; then
  cat "$test_dir/repeated-storage.log" >&2
  exit 1
fi
grep -Fq 'Error: could not inspect PVC default/unavailable.' "$test_dir/repeated-storage.log"
grep -Fq 'LocalPathCleanupLedger default/test-cleanup-ledger' "$test_dir/repeated-storage.log"

for mode in success shutdown-error; do
  bash -euo pipefail -c '
    source "$1"
    mode="$2" events="$3"
    list_ton_statefulsets() { :; }
    stop_ton_for_destructive_cleanup() { echo shutdown >>"$events"; [[ "$mode" == success ]]; }
    cleanup_native_local_pvs() { echo native-volumes >>"$events"; }
    delete_ton_pvcs_for_statefulsets() { echo ton-claims >>"$events"; }
    cleanup_kubectl_debug_pods() { :; }
    cleanup_observability_resources() { echo observability >>"$events"; }
    cleanup_operator_release() { :; }
    cleanup_vault_release() { echo vault >>"$events"; }
    delete_stale_ton_pvcs_without_fleet() { echo retry-ledger >>"$events"; }
    cleanup_native_local_storage_class() { echo native-class >>"$events"; }
    cleanup_encrypted_storage_class() { echo encrypted-class >>"$events"; }
    cleanup_longhorn_release() { echo longhorn >>"$events"; }
    cleanup_kubeton_managed_labeled_resources() { :; }
    verify_uninstall_leftovers() { :; }
    kubectl() {
      case "$*" in
        "get nodes -l ton.ton.org/kubeton-prereq=ready "*) printf "worker-1\t123\n" ;;
        "label node worker-1 ton.ton.org/kubeton-prereq- --resource-version=123")
          echo placement-label >>"$events"
          ;;
        *) echo "unexpected kubectl call: $*" >&2; return 1 ;;
      esac
    }
    rc=0
    run_uninstall_core || rc=$?
    if [[ "$mode" == success ]]; then [[ "$rc" == 0 ]]; else [[ "$rc" != 0 ]]; fi
  ' _ "$repo_root/charts/ton-k8s-operator/kubeton" "$mode" "$test_dir/sequence-$mode.events" \
    >"$test_dir/sequence-$mode.log" 2>&1 || { cat "$test_dir/sequence-$mode.log" >&2; exit 1; }
done

diff -u <(printf '%s\n' shutdown native-volumes ton-claims observability vault retry-ledger native-class encrypted-class longhorn placement-label) \
  "$test_dir/sequence-success.events"
diff -u <(printf '%s\n' shutdown ton-claims observability vault retry-ledger native-class encrypted-class longhorn) \
  "$test_dir/sequence-shutdown-error.events"

echo 'kubeton partial-uninstall shutdown and storage reporting checks: PASS'

#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
source "$repo_root/charts/ton-k8s-operator/kubeton"

test_dir="$(mktemp -d)"
trap 'rm -rf -- "$test_dir"' EXIT
accept=true
prepared=true
server_version=v1.32.0

confirm_native_local_pv_setup() { [[ "$accept" == true ]]; }
resolve_ton_replicas_for_node_check() { echo 2; }
resolve_tonnode_namespace_from_values() { echo default; }
resolve_effective_tonnode_path_scalar() {
  case "$1" in storage.tonWorkSize) echo 700Gi ;; *) echo 20Gi ;; esac
}
KUBETON_NODE_CHECK_TON_DATA_BYTES=$((760 * 1024 ** 3))
KUBETON_NODE_CHECK_DISK_HEADROOM_BYTES=$((20 * 1024 ** 3))

kubectl() {
  case "$*" in
    'version -o json') printf '{"serverVersion":{"gitVersion":"%s"}}\n' "$server_version" ;;
    'get namespace default') ;;
    'get nodes -o json') python3 - <<'PY'
import json
nodes = []
for name in ("worker-a", "worker-b", "control"):
    nodes.append({"metadata": {"name": name, "labels": {"kubernetes.io/hostname": name, "kubernetes.io/os": "linux"}},
                  "spec": {"taints": [{"effect": "NoSchedule"}] if name == "control" else []},
                  "status": {"conditions": [{"type": "Ready", "status": "True"}]}})
print(json.dumps({"items": nodes}))
PY
      ;;
    'get pv -o json') echo '{"items": []}' ;;
    'create --dry-run=server -f '*) ;;
    'create -f '*) cp "${!#}" "$test_dir/$(basename -- "${!#}")" ;;
    '-n default wait '*) ;;
    '-n default get jobs '*) python3 - "$test_dir/jobs.json" "$prepared" <<'PY'
import json
import sys
with open(sys.argv[1]) as source:
    jobs = json.load(source)
for index, job in enumerate(jobs["items"]):
    if sys.argv[2] == "true" or index == 0:
        job["status"] = {"succeeded": 1}
print(json.dumps(jobs))
PY
      ;;
    '-n default delete jobs '*) ;;
    *) echo "unexpected kubectl call: $*" >&2; return 1 ;;
  esac
}

accept=false
if setup_native_local_path; then
  echo 'declining the storage prompt succeeded unexpectedly' >&2
  exit 1
fi
[[ ! -e "$test_dir/jobs.json" && ! -e "$test_dir/storage.json" ]]

accept=true
server_version='v1.32.0+k3s1'
if setup_native_local_path; then
  echo 'native storage setup ran on K3s' >&2
  exit 1
fi
[[ ! -e "$test_dir/jobs.json" ]]

server_version=v1.32.0
prepared=false
if setup_native_local_path >"$test_dir/failed.log" 2>&1; then
  echo 'storage setup passed with too few prepared nodes' >&2
  exit 1
fi
grep -Fq 'only 1 nodes have prepared local storage' "$test_dir/failed.log"
[[ ! -e "$test_dir/volumes.json" && ! -e "$test_dir/storage.json" ]]

prepared=true
setup_native_local_path
python3 - "$test_dir" <<'PY'
import json
import sys
from pathlib import Path

directory = Path(sys.argv[1])
storage = json.loads((directory / "storage.json").read_text())
assert storage["metadata"]["name"] == "local-path"
assert storage["provisioner"] == "kubernetes.io/no-provisioner"
assert storage["volumeBindingMode"] == "WaitForFirstConsumer"
volumes = json.loads((directory / "volumes.json").read_text())["items"]
for node in ("worker-a", "worker-b"):
    on_node = [pv["spec"] for pv in volumes if pv["metadata"]["annotations"]["ton-k8s-operator.neodix42.io/native-local-pv-node"] == node]
    assert sorted(spec["capacity"]["storage"] for spec in on_node) == ["20Gi", "20Gi", "20Gi", "700Gi"]
    for spec in on_node:
        assert spec["persistentVolumeReclaimPolicy"] == "Retain"
        assert spec["accessModes"] == ["ReadWriteOnce"]
        assert spec["local"]["path"].startswith("/var/lib/kubeton/local-pv/")
assert len(volumes) == 8
PY

(
  # The three 20Gi slots are interchangeable for Kubernetes binding. Use an
  # actual generated mytoncore PV to back a stale ton-src PVC.
  claim=ton-src-tonnode-0
  fixture_claim_uid=stale-claim-uid
  reset_marker=ton-k8s-operator.neodix42.io/native-local-pv-reset
  pv_state="$test_dir/pv.json"
  pvc_state="$test_dir/pvc.json"
  recycle_events="$test_dir/recycle-events"
  original_pv="$test_dir/original-pv.json"
  original_pvc="$test_dir/original-pvc.json"
  alias_path=""
  fixture_cleanup_namespace=kube-system
  read -r pv_name pv_path < <(python3 - "$test_dir" "$claim" "$fixture_claim_uid" <<'PY'
import json
import sys
from pathlib import Path

directory, claim, claim_uid = Path(sys.argv[1]), *sys.argv[2:]
volumes = json.loads((directory / "volumes.json").read_text())["items"]
pv = next(pv for pv in volumes if "-worker-a-" in pv["metadata"]["name"]
          and pv["metadata"]["name"].endswith("-mytoncore"))
pv["metadata"].update(uid="native-pv-uid", resourceVersion="1")
pv["spec"]["claimRef"] = {"namespace": "default", "name": claim, "uid": claim_uid}
pv["status"] = {"phase": "Bound"}
pvc = {"metadata": {"namespace": "default", "name": claim, "uid": claim_uid,
                    "labels": {"app.kubernetes.io/managed-by": "ton-k8s-operator",
                               "app.kubernetes.io/name": "ton-node"}},
       "spec": {"storageClassName": "local-path", "volumeName": pv["metadata"]["name"]},
       "status": {"phase": "Bound"}}
(directory / "original-pv.json").write_text(json.dumps(pv))
(directory / "original-pvc.json").write_text(json.dumps(pvc))
print(pv["metadata"]["name"], pv["spec"]["local"]["path"])
PY
  )

  resolve_tonnode_name_from_values() { printf tonnode; }
  resolve_node_name_for_hostname_value() { [[ "$1" == worker-a ]] && printf worker-a; }
  verify_no_pod_references_for_pvc() { [[ "$*" == "default $claim" ]]; }
  local_path_cleanup_namespace() { printf '%s' "$fixture_cleanup_namespace"; }

  mock_pv_state() {
    python3 - "$pv_state" "$reset_marker" "$fixture_claim_uid" "$@" <<'PY'
import json
import sys
from pathlib import Path

path, marker, claim_uid, operation, *args = sys.argv[1:]
marker_value = claim_uid + "/kube-system"
path = Path(path)
pv = json.loads(path.read_text())
metadata, spec, status = (pv[key] for key in ("metadata", "spec", "status"))
if operation == "list":
    items = [pv]
    if args and args[0]:
        items.append({"metadata": {"name": "alias-pv", "uid": "alias-pv-uid"},
                      "spec": {"hostPath": {"path": args[0]}}})
    print(json.dumps({"items": items}))
    sys.exit()
if operation == "phase":
    print(status["phase"])
    sys.exit()
if operation == "assert":
    assert status["phase"] == args[0], pv
    assert ("claimRef" in spec) == (args[1] == "claimed"), pv
    assert metadata["annotations"].get(marker) == (marker_value if args[2] == "marked" else None), pv
    sys.exit()
if operation == "release":
    assert metadata["annotations"][marker] == marker_value
    status["phase"] = "Released"
elif operation == "release-without-marker":
    status["phase"] = "Released"
elif operation == "override-path":
    spec["local"]["path"] = args[0]
else:
    assert operation == "patch"
    patch = json.loads(args[0])
    assert {"op": "test", "path": "/metadata/resourceVersion", "value": metadata["resourceVersion"]} in patch
    for step in patch:
        target = pv
        *parents, field = (key.replace("~1", "/").replace("~0", "~") for key in step["path"][1:].split("/"))
        for key in parents:
            target = target[key]
        if step["op"] == "test":
            assert target[field] == step["value"], step
        elif step["op"] in ("add", "replace"):
            target[field] = step["value"]
        elif step["op"] == "remove":
            del target[field]
        else:
            raise AssertionError(step)
    if "claimRef" not in spec:
        assert status["phase"] == "Released" and marker not in metadata["annotations"]
        status["phase"] = "Available"
metadata["resourceVersion"] = str(int(metadata["resourceVersion"]) + 1)
path.write_text(json.dumps(pv))
PY
  }

  kubectl() {
    case "$*" in
      'get pv -l ton-k8s-operator.neodix42.io/native-local-pv=true -o json') mock_pv_state list ;;
      'get pv -o json') mock_pv_state list "$alias_path" ;;
      'get storageclass local-path '*'jsonpath={.provisioner}') printf kubernetes.io/no-provisioner ;;
      "-n default get pvc $claim") [[ -f "$pvc_state" ]] ;;
      "-n default get pvc $claim -o jsonpath="*'/managed-by}') printf ton-k8s-operator ;;
      "-n default get pvc $claim -o jsonpath="*'/name}') printf ton-node ;;
      "-n default get pvc $claim --ignore-not-found -o json")
        if [[ -f "$pvc_state" ]]; then cat "$pvc_state"; fi ;;
      "-n default get pvc $claim --ignore-not-found -o jsonpath={.metadata.uid}")
        if [[ -f "$pvc_state" ]]; then printf '%s' "$fixture_claim_uid"; fi ;;
      'wait --for=jsonpath='*'=Released pv/'"$pv_name --timeout=120s")
        [[ "$(mock_pv_state phase)" == Released ]] ;;
      "patch pv $pv_name --type=json -p "*)
        mock_pv_state patch "${!#}" || return 1
        if [[ "$(mock_pv_state phase)" == Available ]]; then
          printf 'recycle PV\n' >>"$recycle_events"
        else
          printf 'mark PV\n' >>"$recycle_events"
        fi ;;
      "delete --raw /api/v1/namespaces/default/persistentvolumeclaims/$claim -f -")
        python3 -c 'import json, sys; assert json.load(sys.stdin)["preconditions"]["uid"] == sys.argv[1]' "$fixture_claim_uid" || return 1
        mock_pv_state release || return 1
        rm "$pvc_state"
        printf 'delete PVC\n' >>"$recycle_events" ;;
      *) echo "unexpected recycle kubectl call: $*" >&2; return 1 ;;
    esac
  }

  scrub_native_local_pv() {
    [[ "$*" == "$pv_name native-pv-uid $fixture_claim_uid worker-a $pv_path kube-system" ]] || return 1
    mock_pv_state assert Released claimed marked || return 1
    [[ ! -e "$pvc_state" ]] || return 1
    printf 'scrub directory\n' >>"$recycle_events"
    [[ "$scrub_succeeds" == true ]]
  }

  cp "$original_pv" "$pv_state"
  cp "$original_pvc" "$pvc_state"
  rows=("default"$'\t'"$claim")
  scrub_succeeds=false
  if recycle_stale_native_local_pvs rows; then
    echo 'stale native PV recycling passed despite a failed directory scrub' >&2
    exit 1
  fi
  [[ "$(cat "$recycle_events")" == $'mark PV\ndelete PVC\nscrub directory' ]]
  mock_pv_state assert Released claimed marked

  scrub_succeeds=true
  fixture_cleanup_namespace=another-namespace
  rows=()
  recycle_stale_native_local_pvs rows
  [[ "$(cat "$recycle_events")" == $'mark PV\ndelete PVC\nscrub directory\nscrub directory\nrecycle PV' ]]
  mock_pv_state assert Available unclaimed unmarked
  fixture_cleanup_namespace=kube-system

  cp "$original_pv" "$pv_state"
  cp "$original_pvc" "$pvc_state"
  : >"$recycle_events"
  ton_fleet_resources_exist() { return 1; }
  collect_expected_ton_pvc_rows_from_values() { :; }
  collect_labeled_ton_pvc_rows() { :; }
  collect_existing_kubeton_pvc_rows() {
    local -n out="$2"
    out+=("default"$'\t'"$claim")
  }
  delete_ton_pvcs_for_statefulsets() { return 1; }
  delete_stale_ton_pvcs_before_fresh_start
  [[ "$(cat "$recycle_events")" == $'mark PV\ndelete PVC\nscrub directory\nrecycle PV' ]]
  mock_pv_state assert Available unclaimed unmarked

  cp "$original_pv" "$pv_state"
  mock_pv_state release-without-marker
  : >"$recycle_events"
  recycle_stale_native_local_pvs rows
  [[ ! -s "$recycle_events" ]]
  mock_pv_state assert Released claimed unmarked

  # A lookalike path, a different live PVC UID and an overlapping PV
  # directory must all block cleanup before the reset marker is written.
  for mismatch in path claim alias; do
    cp "$original_pv" "$pv_state"
    cp "$original_pvc" "$pvc_state"
    case "$mismatch" in
      path)
        mock_pv_state override-path "/other-root/$pv_name"
        expected_error='does not match the native local-path storage plan' ;;
      claim)
        sed -i "s/$fixture_claim_uid/recreated-claim-uid/" "$pvc_state"
        expected_error='no longer matches the stale claim' ;;
      alias)
        alias_path="$pv_path/overlap"
        expected_error='overlaps PV alias-pv' ;;
    esac
    rows=("default"$'\t'"$claim")
    if recycle_stale_native_local_pvs rows >"$test_dir/recycle-error" 2>&1; then
      echo "stale native PV recycling accepted a $mismatch mismatch" >&2
      exit 1
    fi
    grep -Fq "$expected_error" "$test_dir/recycle-error" || { cat "$test_dir/recycle-error" >&2; exit 1; }
    [[ ! -s "$recycle_events" && -f "$pvc_state" ]]
    mock_pv_state assert Bound claimed unmarked
  done
)

(
  # Exercise the shell emitted into the cleanup Job using a temp tree and a
  # simulated mount table in place of the privileged host mount.
  target="$test_dir/storage with space"
  job_file="$test_dir/reset-job.yaml"
  mountinfo="$test_dir/mountinfo"
  scrub_script="$test_dir/scrub.sh"
  kubectl() {
    case "$*" in
      '-n kube-system get job kubeton-local-reset-'*) ;;
      '-n kube-system apply -f -') cat >"$job_file" ;;
      '-n kube-system wait --for=condition=Complete job/kubeton-local-reset-'*) ;;
      *) echo "unexpected scrub kubectl call: $*" >&2; return 1 ;;
    esac
  }
  scrub_native_local_pv fixture-pv native-pv-uid stale-claim-uid worker-a "$target" kube-system
  awk '
    /^            - \|$/ { script = 1; next }
    /^            - cleanup$/ { exit }
    script { print substr($0, 15) }
  ' "$job_file" | sed 's@target="/host\$1"@target="$1"@; s@/proc/self/mountinfo@"$MOCK_MOUNTINFO"@' >"$scrub_script"
  [[ -s "$scrub_script" ]]
  run_scrub() { MOCK_MOUNTINFO="$mountinfo" sh -ec "$(cat "$scrub_script")" cleanup "$1"; }

  mkdir -p "$target/nested"
  touch "$target/.stale" "$target/nested/marker" "$test_dir/sibling"
  ln -s "$target" "$test_dir/alias"
  : >"$mountinfo"
  if run_scrub "$test_dir/alias" || run_scrub "$test_dir/sibling"; then
    echo 'scrub accepted a symlink or a non-directory target' >&2
    exit 1
  fi
  printf '24 23 0:1 / %s/nested rw - ext4 /dev/mock rw\n' "${target// /\\040}" >"$mountinfo"
  if run_scrub "$target"; then
    echo 'scrub passed with a nested mount in the target directory' >&2
    exit 1
  fi
  [[ -f "$target/.stale" && -f "$target/nested/marker" ]]
  : >"$mountinfo"
  run_scrub "$target"
  [[ -d "$target" && -z "$(find "$target" -mindepth 1 -print -quit)" && -f "$test_dir/sibling" ]]
)

(
  # Reproduce a fleet whose local-path class and native PVs remain after an
  # earlier uninstall, including a claim that Kubernetes bound to another
  # equal-sized slot. Keep the PV fence durable across a failed host scrub.
  uninstall_state_file="$test_dir/uninstall.json"
  root="$test_dir/host"
  events="$test_dir/uninstall-events"
  mountinfo="$test_dir/uninstall-mountinfo"
  job_path="$test_dir/uninstall-mock.py"
  identity='ton-k8s-operator.neodix42.io/native-local-pv'
  claim=mytonctrl-tonnode-1
  python3 - "$test_dir" "$uninstall_state_file" "$root" "$claim" <<'PY'
import json
import sys
from pathlib import Path

test_dir, state, root = map(Path, sys.argv[1:4])
claim = sys.argv[4]
volumes = json.loads((test_dir / "volumes.json").read_text())["items"]
bound = next(pv for pv in volumes if "-worker-a-" in pv["metadata"]["name"]
             and pv["metadata"]["name"].endswith("-mytoncore"))
unbound = next(pv for pv in volumes if "-worker-b-" in pv["metadata"]["name"]
               and pv["metadata"]["name"].endswith("-ton-src"))
for pv, uid, phase in ((bound, "bound-uid", "Bound"), (unbound, "unbound-uid", "Available")):
    pv["metadata"].update(uid=uid, resourceVersion="1")
    pv["status"] = {"phase": phase}
    directory = root / pv["spec"]["local"]["path"].lstrip("/")
    directory.mkdir(parents=True)
    (directory / "payload").write_text(uid)
bound["spec"]["claimRef"] = {"namespace": "default", "name": claim, "uid": "claim-uid"}
pvc = {"metadata": {"name": claim, "namespace": "default", "uid": "claim-uid", "resourceVersion": "2",
                    "labels": {"app.kubernetes.io/managed-by": "ton-k8s-operator",
                               "app.kubernetes.io/name": "ton-node"}},
       "spec": {"volumeName": bound["metadata"]["name"], "storageClassName": "local-path"}}
foreign = {"metadata": {"name": "foreign-pv", "uid": "foreign-uid"}, "spec": {}}
sc = json.loads((test_dir / "storage.json").read_text())
sc["metadata"].update(uid="storage-uid", resourceVersion="1")
state.write_text(json.dumps({"pvs": [bound, unbound, foreign], "pvc": pvc, "class": sc}))
PY
  cat >"$job_path" <<'PY'
import json
import sys
from pathlib import Path

state_file, events = map(Path, sys.argv[1:3])
args = sys.argv[3:]
state = json.loads(state_file.read_text())
volumes, pvc, sc = (state[key] for key in ("pvs", "pvc", "class"))
identity = "ton-k8s-operator.neodix42.io/native-local-pv"
finalizer = identity + "-cleanup"

def event(message):
    with events.open("a") as output:
        print(message, file=output)

if args == ["get", "pv", "-l", identity + "=true", "-o", "name"]:
    for pv in volumes:
        if pv["metadata"].get("labels", {}).get(identity) == "true":
            print("persistentvolume/" + pv["metadata"]["name"])
elif args == ["get", "pv", "-o", "json"]:
    print(json.dumps({"items": volumes}))
elif args[:4] == ["-n", "default", "get", "pvc"]:
    if pvc:
        print(json.dumps(pvc))
elif args[:3] == ["get", "pvc", "-A"]:
    if pvc:
        print(pvc["spec"]["volumeName"])
elif args[:3] == ["get", "storageclass", "local-path"]:
    if sc:
        print(json.dumps(sc))
elif args[:3] == ["get", "pv,pvc", "-A"]:
    for resource in volumes + ([pvc] if pvc else []):
        print(resource["spec"].get("storageClassName", ""))
elif args[:2] == ["patch", "pv"]:
    pv = next(item for item in volumes if item["metadata"]["name"] == args[2])
    metadata = pv["metadata"]
    test, update = json.loads(args[5])
    assert test["value"] == metadata["resourceVersion"]
    metadata["finalizers"] = update["value"]
    metadata["resourceVersion"] = str(int(metadata["resourceVersion"]) + 1)
    print(metadata["resourceVersion"])
    if not metadata["finalizers"]:
        assert metadata["deletionTimestamp"]
        volumes.remove(pv)
        event("released PV " + pv["status"]["phase"])
elif args[:2] == ["delete", "--raw"]:
    api = args[2]
    if "/persistentvolumes/" in api:
        resource = next(item for item in volumes if item["metadata"]["name"] == api.rsplit("/", 1)[-1])
        assert resource["metadata"]["finalizers"] == [finalizer]
        resource["metadata"]["deletionTimestamp"] = "2026-12-11T00:00:00Z"
        event("fenced PV " + resource["status"]["phase"])
    elif "/persistentvolumeclaims/" in api:
        resource = pvc
        state["pvc"] = None
        event("deleted TON claim")
    else:
        assert api == "/apis/storage.k8s.io/v1/storageclasses/local-path"
        resource = sc
        state["class"] = None
        event("deleted native class")
    preconditions = json.load(sys.stdin)["preconditions"]
    assert all(preconditions[field] == resource["metadata"][field] for field in ("uid", "resourceVersion"))
else:
    sys.exit(f"unexpected native uninstall call {args!r}")
state_file.write_text(json.dumps(state))
PY
  kubectl() { python3 "$job_path" "$uninstall_state_file" "$events" "$@"; }
  resolve_node_name_for_hostname_value() { printf '%s' "$1"; }
  resolve_tonnode_name_from_values() { printf tonnode; }
  verify_no_pod_references_for_pvc() { [[ "$*" == "default $claim" ]]; }
  wait_pvc_gone() { [[ -z "$(kubectl -n "$1" get pvc "$2")" ]]; }
  wait_pv_gone() { [[ "$(kubectl get pv -l "$identity=true" -o name)" != *"/$1"* ]]; }
  recorded_pvc_is_absent_and_unmounted() {
    [[ "$1" == "default/$claim" && "$2" == claim-uid ]] && wait_pvc_gone default "$claim"
  }
  forget_native_local_pv_cleanup_record() {
    [[ "$2 $3 $4" == "bound-uid default/$claim claim-uid" ]] || return 1
    printf 'forgot the completed bound PV record\n' >>"$events"
  }
  cleanup_local_path_provisioner_data() {
    local -n targets="$1"
    local node script clean_rc=0
    [[ ${#targets[@]} -eq 2 ]] || return 1
    for node in worker-a worker-b; do
      script="$(build_local_path_cleanup_script "$node" "" "$1" "$2")" || return 1
      printf '%s\n' "$script" | sed -e "s@^host_root=/host@host_root=$root@" -e "s@/proc/self/mountinfo@$mountinfo@" \
        | sh || clean_rc=1
    done
    return "$clean_rc"
  }

  bound_path="$(find "$root" -type d -name '*-worker-a-*-mytoncore')"
  printf '24 23 0:1 / %s/nested rw - ext4 /dev/mock rw\n' "$bound_path" >"$mountinfo"
  if cleanup_native_local_pvs; then
    echo 'native uninstall succeeded despite the mounted bound PV directory' >&2
    exit 1
  fi
  [[ -f "$bound_path/payload" && "$(kubectl get pv -l "$identity=true" -o name | wc -l)" == 2 ]]
  if cleanup_native_local_storage_class; then
    echo 'native StorageClass was removed while its PVs were still present' >&2
    exit 1
  fi
  : >"$mountinfo"
  cleanup_native_local_pvs
  cleanup_native_local_storage_class
  cleanup_native_local_pvs
  cleanup_native_local_storage_class
  [[ -z "$(find "$root" -type f)" ]]
  [[ "$(cat "$events")" == $'fenced PV Bound\ndeleted TON claim\nfenced PV Available\nforgot the completed bound PV record\nreleased PV Bound\nreleased PV Available\ndeleted native class' ]]
  python3 - "$uninstall_state_file" <<'PY'
import json
import sys
with open(sys.argv[1]) as source:
    state = json.load(source)
assert [pv["metadata"]["name"] for pv in state["pvs"]] == ["foreign-pv"]
PY
)

echo 'kubeton native local PV checks: PASS'

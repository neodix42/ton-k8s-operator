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
echo 'kubeton native local PV checks: PASS'

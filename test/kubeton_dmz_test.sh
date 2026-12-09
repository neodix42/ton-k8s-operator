#!/usr/bin/env bash
set -euo pipefail

repo_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
source "$repo_dir/charts/ton-k8s-operator/kubeton"

test_dir="$(mktemp -d)"
trap 'rm -rf "$test_dir"' EXIT
calls="$test_dir/calls"
server_version='v1.36.7+k3s1'

kubectl() {
  printf '%s\n' "$*" >> "$calls"
  case "$*" in
    'version -o json') printf '{"serverVersion":{"gitVersion":"%s"}}\n' "$server_version" ;;
    'get nodes -o json') cat <<'JSON'
{"items":[{"metadata":{"name":"control-plane","labels":{"node-role.kubernetes.io/control-plane":"true"}},"status":{"conditions":[{"type":"Ready","status":"True"}],"addresses":[{"type":"InternalIP","address":"172.16.236.34"}]}}]}
JSON
      ;;
    *'get tonnodes.ton.ton.org tonnode -o json')
      printf '%s\n' '{"spec":{"replicas":3,"network":{"validatorPort":30001,"quicPort":31001}}}'
      ;;
    *'get services'*) printf '%s\n' '{"items":[{},{},{}]}' ;;
  esac
}

require_bin() { command -v "$1" >/dev/null; }
resolve_tonnode_name_from_values() { echo tonnode; }
resolve_tonnode_namespace_from_values() { echo default; }

run_setup_dmz 2.28.210.106 --gateway-ip 172.16.236.1 > "$test_dir/output"
rg -F 'label node control-plane lbpool.svccontroller.k3s.cattle.io/kubeton-dmz=true' "$calls" >/dev/null
rg -F 'ton-k8s-operator.neodix42.io/dmz-public-ip=2.28.210.106 ton-k8s-operator.neodix42.io/dmz-ports=contiguous' "$calls" >/dev/null
rg -F 'tonnode-2  ADNL 2.28.210.106:30003  QUIC 2.28.210.106:31003' "$test_dir/output" >/dev/null
rg -F 'External router: 172.16.236.1' "$test_dir/output" >/dev/null

: > "$calls"
if run_setup_dmz 172.16.236.1 >/dev/null 2>&1; then
  echo 'Private IPv4 was accepted as the public IPv4' >&2
  exit 1
fi
[[ ! -s "$calls" ]]

server_version='v1.35.5+k3s1'
if run_setup_dmz 2.28.210.106 >/dev/null 2>&1; then
  echo 'K3s without pool-only affinity was accepted' >&2
  exit 1
fi
[[ "$(cat "$calls")" == 'version -o json' ]]

echo 'kubeton DMZ checks: PASS'

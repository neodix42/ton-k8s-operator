#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
kubeton="$repo_root/charts/ton-k8s-operator/kubeton"
fixture="$(mktemp -d)"
trap 'rm -rf "$fixture"' EXIT

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

mkdir "$fixture/bin" "$fixture/backup with spaces"
touch "$fixture/config with spaces.yaml" "$fixture/public map.json" "$fixture/pass phrase"
export KUBETON_COMPLETION_TEST_CLUSTER_CALLS="$fixture/cluster-calls"
cat >"$fixture/bin/kubectl" <<'MOCK'
#!/usr/bin/env bash
printf '%s\n' "$0" >>"$KUBETON_COMPLETION_TEST_CLUSTER_CALLS"
exit 99
MOCK
cp "$fixture/bin/kubectl" "$fixture/bin/helm"
chmod +x "$fixture/bin/kubectl" "$fixture/bin/helm"
export PATH="$fixture/bin:$PATH"

# Completion must be useful without any valid kubeconfig.
export KUBETON_KUBECONFIG="$fixture/missing-config"
"$kubeton" completion bash >"$fixture/completion.bash"
bash -n "$fixture/completion.bash"
source "$fixture/completion.bash"
complete -p kubeton >/dev/null || fail 'completion is not registered for kubeton'
complete -p ./kubeton >/dev/null || fail 'completion is not registered for ./kubeton'

complete_line() {
  COMP_WORDS=("$@")
  COMP_CWORD=$(( $# - 1 ))
  COMPREPLY=()
  _kubeton_complete "$1" "${COMP_WORDS[COMP_CWORD]}" "${COMP_WORDS[COMP_CWORD-1]}"
}

assert_candidate() {
  local candidate
  for candidate in "${COMPREPLY[@]}"; do
    [[ "$candidate" != "$1" ]] || return 0
  done
  fail "missing candidate '$1' for ${COMP_WORDS[*]} (got: ${COMPREPLY[*]})"
}

assert_no_candidate() {
  local candidate
  for candidate in "${COMPREPLY[@]}"; do
    [[ "$candidate" != "$1" ]] || fail "unexpected candidate '$1' for ${COMP_WORDS[*]}"
  done
}

cd "$fixture"

complete_line ./kubeton st
assert_candidate start
assert_candidate status
assert_no_candidate setup-kubeconfig

complete_line ./kubeton ''
assert_candidate completion
assert_no_candidate bootstrap-baremetal

complete_line kubeton completion b
assert_candidate bash

complete_line ./kubeton wallet ''
assert_candidate collect
assert_candidate export
assert_candidate show
assert_no_candidate balance

complete_line ./kubeton wallet show b
assert_candidate balance

complete_line ./kubeton prometheus st
assert_candidate start
assert_candidate stop

complete_line ./kubeton logs ex
assert_candidate expose

complete_line ./kubeton logs expose --pub
assert_candidate --public-host
assert_no_candidate --port

complete_line ./kubeton logs expose --port ''
assert_no_candidate --public-host

complete_line ./kubeton logs expose --port 8427 --
assert_candidate --public-host
assert_no_candidate --port

complete_line ./kubeton restore-fleet backup
assert_candidate 'backup with spaces'
assert_no_candidate 'config with spaces.yaml'

complete_line ./kubeton restore-fleet 'backup with spaces' --pub
assert_candidate --public-ips

complete_line ./kubeton restore-fleet 'backup with spaces' --public-ips pub
assert_candidate 'public map.json'
assert_no_candidate --bootstrap

complete_line ./kubeton restore-fleet --passphrase-file pass
assert_candidate 'pass phrase'

complete_line ./kubeton setup-kubeconfig --from config
assert_candidate 'config with spaces.yaml'
assert_no_candidate --k3s

complete_line ./kubeton setup-kubeconfig --k3s --
assert_candidate --force
assert_no_candidate --from

"$kubeton" help >"$fixture/help.out"
[[ "$(cat "$fixture/help.out")" == *completion* ]] || fail 'completion is missing from help'
if "$kubeton" completion unsupported-shell >"$fixture/invalid.out" 2>"$fixture/invalid.err"; then
  fail 'unknown shells should be rejected'
fi
[[ ! -s "$fixture/invalid.out" ]] || fail 'invalid shell printed executable output'
[[ ! -e "$KUBETON_COMPLETION_TEST_CLUSTER_CALLS" ]] || fail 'completion queried kubectl or Helm'

echo 'kubeton Bash completion checks: PASS'

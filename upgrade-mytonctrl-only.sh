#!/usr/bin/env bash
set -euo pipefail

usage() {
  printf '%s\n' \
    'Usage: ./upgrade-mytonctrl-only.sh <mytonctrl-tag>[@sha256:<digest>]' \
    '' \
    'Example:' \
    '  ./upgrade-mytonctrl-only.sh v1.0.0' \
    '' \
    'Updates the MyTonCtrl image pin in the chart values files.' \
    'A tag alone is resolved using Docker Buildx. Supply a reviewed digest to use it directly.'
}

if [[ $# -ne 1 ]]; then
  usage
  exit 1
fi

TARGET_MYTONCTRL_REF="$1"
if ! [[ "$TARGET_MYTONCTRL_REF" =~ ^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}(@sha256:[a-f0-9]{64})?$ ]]; then
  printf "Error: invalid container image tag or pin '%s'.\n" "$TARGET_MYTONCTRL_REF" >&2
  exit 1
fi

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MYTONCTRL_IMAGE="ghcr.io/neodix42/mytonctrl:${TARGET_MYTONCTRL_REF}"
VALUES_FILE="$ROOT_DIR/charts/ton-k8s-operator/values.yaml"
TON_VALUES_FILE="$ROOT_DIR/charts/ton-k8s-operator/tonnode-values.yaml"

find_image_line() {
  awk '
    /^[^[:space:]#]/ {
      in_ton_node = ($0 ~ /^tonNode:[[:space:]]*(#.*)?$/)
      if (in_ton_node) sections++
    }
    in_ton_node && /^  image:/ { count++; line = NR }
    END {
      if (sections != 1 || count != 1) {
        printf "Error: expected exactly one tonNode.image field in %s\n", FILENAME > "/dev/stderr"
        exit 1
      }
      print line
    }
  ' "$1"
}

# Check every target before modifying either file. Limit replacements to tonNode.
IMAGE_PATTERN='ghcr[.]io/neodix42/mytonctrl(:[A-Za-z0-9_][A-Za-z0-9_.-]*(@sha256:[a-f0-9]{64})?|@sha256:[a-f0-9]{64})'
VALUE_PATTERN="^  image:[[:space:]]*(${IMAGE_PATTERN}|\"${IMAGE_PATTERN}\"|'${IMAGE_PATTERN}')[[:space:]]*(#.*)?$"
image_lines=()
for values_file in "$VALUES_FILE" "$TON_VALUES_FILE"; do
  if [[ ! -f "$values_file" ]]; then
    printf 'Error: required file not found: %s\n' "$values_file" >&2
    exit 1
  fi
  image_line="$(find_image_line "$values_file")" || exit 1
  if ! sed -n "${image_line}p" "$values_file" | grep -Eq "$VALUE_PATTERN"; then
    printf 'Error: unsupported tonNode.image image in %s\n' "$values_file" >&2
    exit 1
  fi
  image_lines+=("$image_line")
done

if [[ "$MYTONCTRL_IMAGE" != *@* ]]; then
  if ! digest="$(docker buildx imagetools inspect "$MYTONCTRL_IMAGE" --format '{{.Manifest.Digest}}')" \
    || ! [[ "$digest" =~ ^sha256:[a-f0-9]{64}$ ]]; then
    printf 'Error: could not resolve the OCI manifest digest for %s. Supply a reviewed tag@sha256:digest.\n' "$MYTONCTRL_IMAGE" >&2
    exit 1
  fi
  MYTONCTRL_IMAGE+="@$digest"
fi

file_index=0
for values_file in "$VALUES_FILE" "$TON_VALUES_FILE"; do
  image_line="${image_lines[$file_index]}"
  sed -E -i "${image_line}s~${IMAGE_PATTERN}~${MYTONCTRL_IMAGE}~" "$values_file"
  sed -n "${image_line}p" "$values_file" | grep -Fq "$MYTONCTRL_IMAGE"
  file_index=$((file_index + 1))
done

printf 'Updated MyTonCtrl image: %s\n' "$MYTONCTRL_IMAGE"

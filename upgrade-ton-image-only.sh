#!/usr/bin/env bash
set -euo pipefail

usage() {
  printf '%s\n' \
    'Usage: ./upgrade-ton-image-only.sh <ton-tag>' \
    '' \
    'Example:' \
    '  ./upgrade-ton-image-only.sh v2026.08-amd64' \
    '' \
    'Updates only the TON image tag in the chart values files.'
}

if [[ $# -ne 1 ]]; then
  usage
  exit 1
fi

TARGET_TON_TAG="$1"
if ! [[ "$TARGET_TON_TAG" =~ ^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$ ]]; then
  printf "Error: invalid container image tag '%s'.\n" "$TARGET_TON_TAG" >&2
  exit 1
fi

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TON_IMAGE="ghcr.io/ton-blockchain/ton:${TARGET_TON_TAG}"
VALUES_FILE="$ROOT_DIR/charts/ton-k8s-operator/values.yaml"
TON_VALUES_FILE="$ROOT_DIR/charts/ton-k8s-operator/tonnode-values.yaml"

find_image_line() {
  awk '
    /^[^[:space:]#]/ {
      in_ton_node = ($0 ~ /^tonNode:[[:space:]]*(#.*)?$/)
      if (in_ton_node) sections++
    }
    in_ton_node && /^  tonImage:/ { count++; line = NR }
    END {
      if (sections != 1 || count != 1) {
        printf "Error: expected exactly one tonNode.tonImage field in %s\n", FILENAME > "/dev/stderr"
        exit 1
      }
      print line
    }
  ' "$1"
}

# Check every target before modifying either file. Limit replacements to tonNode.
IMAGE_PATTERN='ghcr[.]io/ton-blockchain/ton:[A-Za-z0-9_][A-Za-z0-9_.-]*'
VALUE_PATTERN="^  tonImage:[[:space:]]*(${IMAGE_PATTERN}|\"${IMAGE_PATTERN}\"|'${IMAGE_PATTERN}')[[:space:]]*(#.*)?$"
image_lines=()
for values_file in "$VALUES_FILE" "$TON_VALUES_FILE"; do
  if [[ ! -f "$values_file" ]]; then
    printf 'Error: required file not found: %s\n' "$values_file" >&2
    exit 1
  fi
  image_line="$(find_image_line "$values_file")" || exit 1
  if ! sed -n "${image_line}p" "$values_file" | grep -Eq "$VALUE_PATTERN"; then
    printf 'Error: unsupported tonNode.tonImage image in %s\n' "$values_file" >&2
    exit 1
  fi
  image_lines+=("$image_line")
done

file_index=0
for values_file in "$VALUES_FILE" "$TON_VALUES_FILE"; do
  image_line="${image_lines[$file_index]}"
  sed -E -i "${image_line}s|${IMAGE_PATTERN}|${TON_IMAGE}|" "$values_file"
  sed -n "${image_line}p" "$values_file" | grep -Fq "$TON_IMAGE"
  file_index=$((file_index + 1))
done

printf 'Updated TON image: %s\n' "$TON_IMAGE"

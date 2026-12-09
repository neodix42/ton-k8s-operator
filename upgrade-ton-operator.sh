#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
Usage:
  ./upgrade-ton-operator.sh <version>

Example:
  ./upgrade-ton-operator.sh 0.1.24
  ./upgrade-ton-operator.sh v0.1.24
EOF
}

if [[ $# -ne 1 ]]; then
  usage
  exit 1
fi

TARGET_VERSION="${1#v}"
VERSION_PATTERN='[0-9]+\.[0-9]+\.[0-9]+([-.][0-9A-Za-z.-]+)?'
if ! [[ "$TARGET_VERSION" =~ ^${VERSION_PATTERN}$ ]]; then
  echo "Error: invalid version '$1'. Expected semver like 0.1.24 or v0.1.24" >&2
  exit 1
fi

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

CHART_FILE="$ROOT_DIR/charts/ton-k8s-operator/Chart.yaml"
VALUES_FILE="$ROOT_DIR/charts/ton-k8s-operator/values.yaml"
OP_VALUES_FILE="$ROOT_DIR/charts/ton-k8s-operator/operator-values.yaml"
DOCKERFILE="$ROOT_DIR/Dockerfile"
KUSTOMIZATION="$ROOT_DIR/config/manager/kustomization.yaml"
INSTALL_YAML="$ROOT_DIR/dist/install.yaml"
README="$ROOT_DIR/README.md"
INSTALL_SH="$ROOT_DIR/install.sh"

for file in "$CHART_FILE" "$VALUES_FILE" "$OP_VALUES_FILE" "$DOCKERFILE" "$KUSTOMIZATION" "$INSTALL_YAML" "$README" "$INSTALL_SH"; do
  if [[ ! -f "$file" ]]; then
    echo "Error: required file not found: $file" >&2
    exit 1
  fi
done

# Check every replacement before changing any files. A renamed or missing field
# must not leave a partially bumped release behind.
require_match() {
  local pattern="$1" file="$2"
  if ! grep -Eq -- "$pattern" "$file"; then
    echo "Error: expected version reference not found in $file: $pattern" >&2
    exit 1
  fi
}

find_operator_tag_line() {
  awk '
    /^[^[:space:]#]/ {
      in_image = ($0 ~ /^image:[[:space:]]*(#.*)?$/)
      if (in_image) sections++
    }
    in_image && /^  tag:/ { count++; line = NR }
    END {
      if (sections != 1 || count != 1) {
        printf "Error: expected exactly one image.tag field in %s\n", FILENAME > "/dev/stderr"
        exit 1
      }
      print line
    }
  ' "$1"
}

README_INSTALL_PATTERN="(https://github\\.com/neodix42/ton-k8s-operator/releases/download/)v?${VERSION_PATTERN}(/install\\.sh)"
README_DIR_PATTERN="(^[[:blank:]]*cd[[:blank:]]+[\"']?(\\./)?ton-k8s-operator-)v?${VERSION_PATTERN}"
README_UPGRADE_PATTERN="(^[[:blank:]]*\\./upgrade-ton-operator\\.sh[[:blank:]]+)v?${VERSION_PATTERN}"
README_COMMIT_PATTERN="(^[[:blank:]]*git commit -m [\"']release: )v?${VERSION_PATTERN}"

require_match '^version: ' "$CHART_FILE"
require_match '^appVersion:' "$CHART_FILE"
VALUES_TAG_LINE="$(find_operator_tag_line "$VALUES_FILE")" || exit 1
OP_VALUES_TAG_LINE="$(find_operator_tag_line "$OP_VALUES_FILE")" || exit 1
require_match '^ARG VERSION=' "$DOCKERFILE"
require_match '^[[:space:]]*newTag:' "$KUSTOMIZATION"
require_match 'image: ghcr\.io/neodix42/ton-k8s-operator:[^[:space:]]+' "$INSTALL_YAML"
GATEWAY_IMAGE_LINE="$(awk '
  previous ~ /^[[:space:]]+- name: KUBETON_GATEWAY_IMAGE$/ &&
    /^[[:space:]]+value: ghcr\.io\/neodix42\/ton-k8s-operator:[^[:space:]]+/ { count++; line = NR }
  { previous = $0 }
  END {
    if (count != 1) {
      printf "Error: expected exactly one KUBETON_GATEWAY_IMAGE value in %s\n", FILENAME > "/dev/stderr"
      exit 1
    }
    print line
  }
' "$INSTALL_YAML")" || exit 1
require_match '^CHART_VERSION=' "$INSTALL_SH"
for pattern in "$README_INSTALL_PATTERN" "$README_DIR_PATTERN" "$README_UPGRADE_PATTERN" "$README_COMMIT_PATTERN"; do
  require_match "$pattern" "$README"
done

CURRENT_CHART_VERSION="$(awk -F': ' '/^version:/{print $2; exit}' "$CHART_FILE" | tr -d '"')"
CURRENT_APP_VERSION="$(awk -F': ' '/^appVersion:/{print $2; exit}' "$CHART_FILE" | tr -d '"')"

# Operator release: bump chart version + appVersion + operator image pins.
sed -E -i "s|^version: .*$|version: ${TARGET_VERSION}|" "$CHART_FILE"
sed -E -i "s|^appVersion:.*$|appVersion: \"${TARGET_VERSION}\"|" "$CHART_FILE"
sed -E -i "${VALUES_TAG_LINE}s|^  tag:.*$|  tag: ${TARGET_VERSION}|" "$VALUES_FILE"
sed -E -i "${OP_VALUES_TAG_LINE}s|^  tag:.*$|  tag: ${TARGET_VERSION}|" "$OP_VALUES_FILE"
sed -E -i "s|^ARG VERSION=.*$|ARG VERSION=${TARGET_VERSION}|" "$DOCKERFILE"
sed -E -i "s|^([[:space:]]*newTag:).*$|\\1 ${TARGET_VERSION}|" "$KUSTOMIZATION"
sed -E -i "s|(image: ghcr\\.io/neodix42/ton-k8s-operator:)[^[:space:]]+|\\1${TARGET_VERSION}|g" "$INSTALL_YAML"
sed -E -i "${GATEWAY_IMAGE_LINE}s|(value: ghcr\\.io/neodix42/ton-k8s-operator:)[^[:space:]]+|\\1${TARGET_VERSION}|" "$INSTALL_YAML"

# Installer URLs, extracted directories and release examples use the chart
# version. Match each reference independently to repair already mixed versions.
# Historical notes and unrelated component versions remain unchanged.
sed -E -i \
  -e "s|${README_INSTALL_PATTERN}|\\1${TARGET_VERSION}\\3|g" \
  -e "s|${README_DIR_PATTERN}|\\1${TARGET_VERSION}|" \
  -e "s|${README_UPGRADE_PATTERN}|\\1${TARGET_VERSION}|" \
  -e "s|${README_COMMIT_PATTERN}|\\1${TARGET_VERSION}|" "$README"
sed -E -i "s|^CHART_VERSION=.*$|CHART_VERSION=\"${TARGET_VERSION}\"|" "$INSTALL_SH"

grep -Fxq "version: ${TARGET_VERSION}" "$CHART_FILE"
grep -Fxq "appVersion: \"${TARGET_VERSION}\"" "$CHART_FILE"
grep -Fxq "  tag: ${TARGET_VERSION}" "$VALUES_FILE"
grep -Fxq "  tag: ${TARGET_VERSION}" "$OP_VALUES_FILE"
grep -Fxq "ARG VERSION=${TARGET_VERSION}" "$DOCKERFILE"
grep -Fq "newTag: ${TARGET_VERSION}" "$KUSTOMIZATION"
grep -Fq "image: ghcr.io/neodix42/ton-k8s-operator:${TARGET_VERSION}" "$INSTALL_YAML"
grep -Fq "value: ghcr.io/neodix42/ton-k8s-operator:${TARGET_VERSION}" "$INSTALL_YAML"
grep -Fq "releases/download/${TARGET_VERSION}/install.sh" "$README"
grep -Fq "ton-k8s-operator-${TARGET_VERSION}" "$README"
TARGET_VERSION_PATTERN="${TARGET_VERSION//./[.]}"
require_match "^[[:blank:]]*\\./upgrade-ton-operator\\.sh[[:blank:]]+${TARGET_VERSION_PATTERN}([[:blank:]]|$)" "$README"
require_match "^[[:blank:]]*git commit -m [\"']release: ${TARGET_VERSION_PATTERN}[\"']" "$README"
grep -Fxq "CHART_VERSION=\"${TARGET_VERSION}\"" "$INSTALL_SH"

echo "Updated operator release version:"
echo "- chart version: ${CURRENT_CHART_VERSION} -> ${TARGET_VERSION}"
echo "- appVersion:    ${CURRENT_APP_VERSION} -> ${TARGET_VERSION}"
echo
echo "Changed files:"
echo "- charts/ton-k8s-operator/Chart.yaml"
echo "- charts/ton-k8s-operator/values.yaml"
echo "- charts/ton-k8s-operator/operator-values.yaml"
echo "- Dockerfile"
echo "- config/manager/kustomization.yaml"
echo "- dist/install.yaml"
echo "- README.md"
echo "- install.sh"

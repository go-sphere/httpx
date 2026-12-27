#!/usr/bin/env bash

set -euo pipefail

ROOT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
GO_BIN=${GO:-go}
APIDIFF_VERSION=${APIDIFF_VERSION:-v0.0.0-20261113113407-e3970619a1a4}
ALLOWLIST="$ROOT_DIR/compat/api-incompatibilities.txt"
MODULE_PATH=github.com/go-sphere/httpx

export GOWORK=off

if [[ ! -f "$ALLOWLIST" ]]; then
	echo "API compatibility allowlist not found: $ALLOWLIST" >&2
	exit 1
fi

baseline_resolution_failed() {
	echo "Cannot resolve a baseline release tag from git history." >&2
	echo "A shallow clone without tags is the usual cause: actions/checkout needs fetch-depth: 0." >&2
	echo "Set API_BASELINE to compare against a specific tag instead." >&2
	exit 1
}

resolve_baseline_version() {
	if [[ -n "${API_BASELINE:-}" ]]; then
		printf '%s\n' "$API_BASELINE"
		return
	fi
	local tag
	tag=$(git -C "$ROOT_DIR" describe --tags --abbrev=0 --match 'v[0-9]*' 2>/dev/null) || baseline_resolution_failed
	if git -C "$ROOT_DIR" tag --points-at HEAD | grep -Fxq "$tag"; then
		tag=$(git -C "$ROOT_DIR" describe --tags --abbrev=0 --match 'v[0-9]*' HEAD^ 2>/dev/null) || baseline_resolution_failed
	fi
	printf '%s\n' "$tag"
}

baseline_version=$(resolve_baseline_version)

work_dir=$(mktemp -d)
trap 'chmod -R u+w "$work_dir" 2>/dev/null; rm -rf "$work_dir"' EXIT

apidiff_bin="$work_dir/apidiff"
GOBIN="$work_dir" "$GO_BIN" install "golang.org/x/exp/cmd/apidiff@$APIDIFF_VERSION"

baseline_dir="$work_dir/baseline"
old_api="$work_dir/old.api"
new_api="$work_dir/new.api"
changes_file="$work_dir/changes.txt"
mkdir -p "$baseline_dir"

(
	cd "$baseline_dir"
	"$GO_BIN" mod init httpx-api-baseline >/dev/null
	GOPRIVATE="github.com/go-sphere/*" "$GO_BIN" get "$MODULE_PATH@$baseline_version" >/dev/null
	"$apidiff_bin" -m -w "$old_api" "$MODULE_PATH"
)

(
	cd "$ROOT_DIR"
	"$apidiff_bin" -m -w "$new_api" "$MODULE_PATH"
)

if [[ ! -s "$old_api" || ! -s "$new_api" ]]; then
	echo "Failed to export API snapshot for $MODULE_PATH" >&2
	exit 1
fi

if ! "$apidiff_bin" -m -incompatible "$old_api" "$new_api" >"$changes_file"; then
	echo "apidiff failed comparing $MODULE_PATH relative to $baseline_version" >&2
	exit 1
fi

unexpected_file="$work_dir/unexpected.txt"
: >"$unexpected_file"
while IFS= read -r change; do
	[[ -z "$change" ]] && continue
	if ! grep -Fqx -- "$change" "$ALLOWLIST"; then
		printf '%s\n' "$change" >>"$unexpected_file"
	fi
done <"$changes_file"

if [[ -s "$unexpected_file" ]]; then
	echo "Incompatible API changes in $MODULE_PATH relative to $baseline_version:" >&2
	cat "$unexpected_file" >&2
	exit 1
fi

echo "API compatibility check passed for $MODULE_PATH ($baseline_version)"

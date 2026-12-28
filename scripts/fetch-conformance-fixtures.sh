#!/usr/bin/env bash
#
# Fetch the PromptPack spec's behavioral conformance fixtures into
# runtime/composition/engine/testdata/conformance/. This script is the ONLY
# sanctioned way to change those files: they are VERBATIM MIRRORS, and a runtime
# graded against fixtures it edits proves nothing. If one fails, fix the runtime
# or report the fixture to the spec.
#
# TestSpecConformance (runtime/composition/engine/conformance_test.go) runs
# them. The spec does not put them in a release, so they are pinned to a commit
# of its main branch.
#
# Usage: scripts/fetch-conformance-fixtures.sh [DEST_DIR]
#
set -euo pipefail

COMMIT="c592c016a239a1e1e3cec660b0ea09dacb6e901f"
SUITES=(foreach)

DEST="${1:-runtime/composition/engine/testdata/conformance}"
URL="https://codeload.github.com/AltairaLabs/promptpack-spec/tar.gz/${COMMIT}"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

echo "Fetching ${URL}"
# GitHub answers 5xx under load; retry before calling it a failure.
curl -fsSL --max-time 60 --retry 4 --retry-all-errors --retry-delay 5 "$URL" -o "$tmp/spec.tar.gz"
mkdir "$tmp/spec"
tar -xzf "$tmp/spec.tar.gz" -C "$tmp/spec" --strip-components=1

for suite in "${SUITES[@]}"; do
  if [ ! -f "$tmp/spec/conformance/$suite/pack.yaml" ]; then
    echo "::error::promptpack-spec ${COMMIT} has no conformance/${suite}/pack.yaml; refusing to install it" >&2
    exit 1
  fi
  rm -rf "${DEST:?}/$suite"
  mkdir -p "$DEST/$suite"
  cp "$tmp/spec/conformance/$suite/"*.yaml "$DEST/$suite/"
  chmod 644 "$DEST/$suite/"*.yaml
  echo "✓ Wrote ${DEST}/${suite}"
done

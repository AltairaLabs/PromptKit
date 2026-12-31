#!/usr/bin/env bash
#
# Fetch the PromptPack spec's behavioral conformance fixtures into
# runtime/composition/engine/testdata/conformance/. This script is the ONLY
# sanctioned way to change those files: they are VERBATIM MIRRORS, and a runtime
# graded against fixtures it edits proves nothing. If one fails, fix the runtime
# or report the fixture to the spec.
#
# TestSpecConformance (runtime/composition/engine/conformance_test.go) runs
# foreach, and the SDK runs durable-compositions (TestDurableConformance),
# step-prompts (TestStepPromptConformance) and exit-gates (TestExitGateConformance). The spec does not put them in a
# release, so they are pinned to a commit of its main branch.
#
# Usage: scripts/fetch-conformance-fixtures.sh [DEST_DIR]
#
set -euo pipefail

COMMIT="c653b8cad002d0004b3758d0a27d103f16eb2169"
SUITES=(foreach durable-compositions step-prompts exit-gates)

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
  if ! compgen -G "$tmp/spec/conformance/$suite/pack*.yaml" >/dev/null; then
    echo "::error::promptpack-spec ${COMMIT} has no pack in conformance/${suite}; refusing to install it" >&2
    exit 1
  fi
  rm -rf "${DEST:?}/$suite"
  mkdir -p "$DEST"
  cp -R "$tmp/spec/conformance/$suite" "$DEST/$suite"
  find "$DEST/$suite" -type f -exec chmod 644 {} +
  echo "✓ Wrote ${DEST}/${suite}"
done

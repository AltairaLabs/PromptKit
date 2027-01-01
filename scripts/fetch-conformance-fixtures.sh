#!/usr/bin/env bash
#
# Fetch the PromptPack spec's behavioral conformance fixtures into
# runtime/composition/engine/testdata/conformance/, and those for teams into
# runtime/composition/team/teamtest/testdata/teams/, where package teamtest embeds them.
# This script is the ONLY
# sanctioned way to change those files: they are VERBATIM MIRRORS, and a runtime
# graded against fixtures it edits proves nothing. If one fails, fix the runtime
# or report the fixture to the spec.
#
# TestSpecConformance (runtime/composition/engine/conformance_test.go) runs
# foreach, and the SDK runs durable-compositions (TestDurableConformance),
# step-prompts (TestStepPromptConformance) and exit-gates (TestExitGateConformance). The spec does not put them in a
# release, so they are pinned to a commit of its main branch.
#
# Usage: scripts/fetch-conformance-fixtures.sh [DEST_DIR [TEAMS_DIR]]
#
set -euo pipefail

COMMIT="6f2bcb27aeae6df9d914df9376b111a35ca2ba90"
SUITES=(foreach durable-compositions step-prompts exit-gates)

DEST="${1:-runtime/composition/engine/testdata/conformance}"
TEAMS="${2:-runtime/composition/team/teamtest/testdata/teams}"
URL="https://codeload.github.com/AltairaLabs/promptpack-spec/tar.gz/${COMMIT}"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

echo "Fetching ${URL}"
# GitHub answers 5xx under load; retry before calling it a failure.
curl -fsSL --max-time 60 --retry 4 --retry-all-errors --retry-delay 5 "$URL" -o "$tmp/spec.tar.gz"
mkdir "$tmp/spec"
tar -xzf "$tmp/spec.tar.gz" -C "$tmp/spec" --strip-components=1

install_suite() { # suite, destination
  local suite="$1" dest="$2"
  if ! compgen -G "$tmp/spec/conformance/$suite/pack*.yaml" >/dev/null; then
    echo "::error::promptpack-spec ${COMMIT} has no pack in conformance/${suite}; refusing to install it" >&2
    exit 1
  fi
  rm -rf "${dest:?}"
  mkdir -p "$(dirname "$dest")"
  cp -R "$tmp/spec/conformance/$suite" "$dest"
  find "$dest" -type f -exec chmod 644 {} +
  echo "✓ Wrote ${dest}"
}

for suite in "${SUITES[@]}"; do
  install_suite "$suite" "${DEST:?}/$suite"
done
install_suite teams "$TEAMS"

#!/bin/bash
set -eu
set -o pipefail
shopt -s inherit_errexit

echo "Checking that lxc flag completion functions are wrapped with safeCompletionWrapper()..."

OUT=$(git grep -n --untracked -P '\.RegisterFlagCompletionFunc' -- 'lxc/*.go' | grep -v 'safeCompletionWrapper' || true)
if [ -n "${OUT}" ]; then
  echo "ERROR: RegisterFlagCompletionFunc called without safeCompletionWrapper():"
  echo "${OUT}"
  exit 1
fi

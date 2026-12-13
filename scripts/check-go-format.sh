#!/usr/bin/env bash
set -euo pipefail

# Restrict the check to tracked files so it skips the restored module cache.
unformatted=$(git ls-files -z '*.go' | xargs -0 gofmt -s -l)
if [[ -n "$unformatted" ]]; then
    printf '%s\n' "$unformatted"
    exit 1
fi

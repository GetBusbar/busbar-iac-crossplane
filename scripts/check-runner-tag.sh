#!/bin/sh
set -eu

expected=$1
if [ "$CI_COMMIT_REF_PROTECTED" = true ] && [ "$CI_PIPELINE_SOURCE" != merge_request_event ]; then
    expected=$expected-protected
fi
case "$CI_JOB_TAGS" in
    *"\"$expected\""*) ;;
    *) printf 'expected the %s runner tag\n' "$expected" >&2; exit 1 ;;
esac

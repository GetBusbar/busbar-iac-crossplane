#!/bin/sh
set -eu

expected=$1
case "$CI_JOB_TAGS" in
    *"\"$expected\""*) ;;
    *) printf 'expected the %s runner tag\n' "$expected" >&2; exit 1 ;;
esac

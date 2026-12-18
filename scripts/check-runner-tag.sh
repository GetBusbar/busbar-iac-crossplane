#!/bin/sh
set -eu

expected=${1:-${CI_JOB_TAGS:-}}
if [ -z "$expected" ]; then
    printf 'usage: %s <runner-tag> (with CI_RUNNER_TAGS set)\n' "$0" >&2
    exit 1
fi
tags=${CI_RUNNER_TAGS:-}
if [ -z "$tags" ]; then
    printf 'CI_RUNNER_TAGS is empty; expected the %s runner tag\n' "$expected" >&2
    exit 1
fi

if ! printf '%s\n' "$tags" | awk -v expected="$expected" '
BEGIN { RS=""; ORS="" }
{
    s = $0
    gsub(/^[[:space:]]+|[[:space:]]+$/, "", s)
    if (substr(s, 1, 1) != "[" || substr(s, length(s), 1) != "]") exit 1
    s = substr(s, 2, length(s) - 2)
    gsub(/^[[:space:]]+|[[:space:]]+$/, "", s)
    if (s == "") exit 1

    i = 1
    n = length(s)
    found = 0
    while (i <= n) {
        while (i <= n && substr(s, i, 1) ~ /[[:space:]]/) i++
        if (i > n || substr(s, i, 1) != "\"") exit 1
        i++
        val = ""
        closed = 0
        while (i <= n) {
            c = substr(s, i, 1)
            if (c == "\\") {
                i++
                if (i > n) exit 1
                esc = substr(s, i, 1)
                if (esc == "\"" || esc == "\\" || esc == "/") val = val esc
                else if (esc == "b") val = val "\b"
                else if (esc == "f") val = val "\f"
                else if (esc == "n") val = val "\n"
                else if (esc == "r") val = val "\r"
                else if (esc == "t") val = val "\t"
                else exit 1
                i++
            } else if (c == "\"") {
                closed = 1
                i++
                break
            } else {
                val = val c
                i++
            }
        }
        if (!closed) exit 1
        if (val == expected) found = 1
        while (i <= n && substr(s, i, 1) ~ /[[:space:]]/) i++
        if (i <= n) {
            if (substr(s, i, 1) != ",") exit 1
            i++
            while (i <= n && substr(s, i, 1) ~ /[[:space:]]/) i++
            if (i > n) exit 1
        }
    }
    exit (found ? 0 : 1)
}
'; then
    printf 'expected the %s runner tag in CI_RUNNER_TAGS=%s\n' "$expected" "$tags" >&2
    exit 1
fi

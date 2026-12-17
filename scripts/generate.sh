#!/usr/bin/env bash
set -euo pipefail

provider_source=${1:?missing Terraform provider source}
provider_docs=${2:?missing Terraform provider docs path}
root=$(cd "$(dirname "$0")/.." && pwd)
stage=$(mktemp -d "${TMPDIR:-/tmp}/busbar-generation.XXXXXXXX")
backup=$(mktemp -d "$root/.generate-backup.XXXXXXXX")
outputs=(apis internal/controller package/crds examples-generated config/provider-metadata.yaml config/schema.json)
absent=()
backed_up=()

cleanup() {
    result=$?
    trap - EXIT
    if [ "$result" -ne 0 ]; then
        for output in "${absent[@]-}"; do
            [ -n "$output" ] || continue
            rm -rf "$root/$output"
        done
        for output in "${backed_up[@]-}"; do
            [ -n "$output" ] || continue
            if [ -e "$backup/$output" ]; then
                rm -rf "$root/$output"
                mv "$backup/$output" "$root/$output" || {
                    printf 'Could not restore %s. Backup is at %s\n' "$output" "$backup/$output" >&2
                    exit 1
                }
            fi
        done
    fi
    rm -rf "$stage" "$backup"
    exit "$result"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

cp -R "$root/apis" "$root/cmd" "$root/config" "$root/hack" "$root/internal" "$root/go.mod" "$root/go.sum" "$stage/"
if [ -n "${TERRAFORM_PROVIDER_SCHEMA:-}" ]; then
    cp "$TERRAFORM_PROVIDER_SCHEMA" "$stage/config/schema.json"
fi
mkdir -p "$stage/package/crds"
find "$stage/apis" -iname 'zz_*' ! -iname 'zz_generated.managed*.go' ! -path '*/v1beta1/*' -delete
find "$stage/internal/controller" -iname 'zz_*' -delete
find "$stage/apis" "$stage/internal/controller" -type d -empty -delete

(
    cd "$stage/apis"
    go run github.com/crossplane/upjet/v2/cmd/scraper -n "$provider_source" -r "$provider_docs" -o ../config/provider-metadata.yaml
    go run ../cmd/generator ..
    go run -tags generate sigs.k8s.io/controller-tools/cmd/controller-gen object:headerFile=../hack/boilerplate.go.txt paths=./... crd:allowDangerousTypes=true,crdVersions=v1 output:artifacts:config=../package/crds
    go run -tags generate github.com/crossplane/crossplane-tools/cmd/angryjet generate-methodsets --header-file=../hack/boilerplate.go.txt ./...
    go run ../cmd/generator --post-angryjet ..
)

for output in "${outputs[@]}"; do
    test -e "$stage/$output"
    mkdir -p "$backup/$(dirname "$output")"
done
for output in "${outputs[@]}"; do
    if [ -e "$root/$output" ]; then
        mv "$root/$output" "$backup/$output"
        backed_up+=("$output")
    else
        absent+=("$output")
    fi
    mv "$stage/$output" "$root/$output"
done

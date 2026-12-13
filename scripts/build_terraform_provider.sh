#!/bin/sh
# Build the exact upstream source used by schema acquisition and provider images.
set -eu
export GOTOOLCHAIN=local GOWORK=off CGO_ENABLED=0

: "${TERRAFORM_PROVIDER_REPO:?required}"
: "${TERRAFORM_PROVIDER_REF:?required}"
: "${TERRAFORM_PROVIDER_VERSION:?required}"
: "${TERRAFORM_PROVIDER_GO_VERSION:?required}"
source_dir=${1:?source checkout directory required}
binary_path=${2:?output binary path required}

case "${TERRAFORM_PROVIDER_REF}" in
    *[!0-9a-f]*) echo "TERRAFORM_PROVIDER_REF must be a full lowercase commit SHA" >&2; exit 1 ;;
esac
if test "${#TERRAFORM_PROVIDER_REF}" != 40; then
    echo "TERRAFORM_PROVIDER_REF must be a full 40-character commit SHA" >&2
    exit 1
fi
case "${source_dir}" in /*) ;; *) echo "source directory must be absolute" >&2; exit 1 ;; esac
case "${binary_path}" in /*) ;; *) echo "binary path must be absolute" >&2; exit 1 ;; esac
go_version=$(go env GOVERSION)
if test "${go_version}" != "go${TERRAFORM_PROVIDER_GO_VERSION}"; then
    echo "Go ${TERRAFORM_PROVIDER_GO_VERSION} is required, found ${go_version}" >&2
    exit 1
fi

mkdir -p "${source_dir}"
if ! test -d "${source_dir}/.git"; then
    git -C "${source_dir}" init
    git -C "${source_dir}" remote add origin "${TERRAFORM_PROVIDER_REPO}"
fi
if test "$(git -C "${source_dir}" remote get-url origin)" != "${TERRAFORM_PROVIDER_REPO}"; then
    echo "${source_dir} is not a checkout of ${TERRAFORM_PROVIDER_REPO}" >&2
    exit 1
fi
git_status=$(git -C "${source_dir}" status --porcelain --untracked-files=all --ignored=matching)
if test -n "${git_status}"; then
    echo "${source_dir} has local or ignored files; remove it to rebuild from ${TERRAFORM_PROVIDER_REF}" >&2
    exit 1
fi
if test "$(git -C "${source_dir}" config --get core.sparseCheckout || true)" = true; then
    git -C "${source_dir}" sparse-checkout disable
fi
if ! git -C "${source_dir}" cat-file -e "${TERRAFORM_PROVIDER_REF}^{commit}" 2>/dev/null; then
    git -C "${source_dir}" fetch --depth=1 origin "${TERRAFORM_PROVIDER_REF}"
fi
git -C "${source_dir}" checkout --detach "${TERRAFORM_PROVIDER_REF}"
if test "$(git -C "${source_dir}" rev-parse HEAD)" != "${TERRAFORM_PROVIDER_REF}"; then
    echo "${source_dir} is not at ${TERRAFORM_PROVIDER_REF}" >&2
    exit 1
fi
mkdir -p "$(dirname "${binary_path}")"
GOTOOLCHAIN=local GOWORK=off CGO_ENABLED=0 \
    go -C "${source_dir}" build -mod=readonly -trimpath \
    -ldflags "-s -w -X main.version=${TERRAFORM_PROVIDER_VERSION}" \
    -o "${binary_path}" .
git -C "${source_dir}" diff --exit-code -- go.mod go.sum

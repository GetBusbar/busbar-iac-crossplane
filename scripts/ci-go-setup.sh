# Sourced by .gitlab-ci.yml .go-setup (`. scripts/ci-go-setup.sh`): the Mac host carries no Go. Installs the
# darwin-arm64 Go toolchain go.mod names and the golangci-lint the Makefile pins (GOLANGCILINT_VERSION), each
# sha256-verified against the table below, into the job's build dir outside the checkout (the runner removes it after
# the job). Their archives, the modules and the build cache live in the shared go archive go-check extends (busbar-ci
# .trusted-go-cache: .cache/go and .cache/go-build in the checkout, git-ignored; gofmt reads tracked files only and
# ./... skips dot dirs), so a tool archive is downloaded only when the cached copy is missing or fails its sha256, and
# is checked before every use. A go.mod or Makefile bump without a matching row here fails loudly instead of drifting.
go_version=$(sed -n 's/^go \([0-9][0-9.]*\)$/\1/p' go.mod)
lint_version=$(sed -n 's/^GOLANGCILINT_VERSION ?= \([0-9][0-9.]*\)$/\1/p' Makefile)
case "$go_version" in
  1.26.12) go_sha256=8b4ad658d0e26c675a8ea1577dd19720e0abaa71d1b74745fb780e271889674d ;;
  *) echo "scripts/ci-go-setup.sh: no sha256 pin for go${go_version:-?} darwin-arm64 (go.mod); add one" >&2; return 1 ;;
esac
case "$lint_version" in
  2.12.1) lint_sha256=393a64ef9b75a5b6c8c8bf8895b8d8208790e6690a43de19a12f3f8bc0e9ad52 ;;
  *) echo "scripts/ci-go-setup.sh: no sha256 pin for golangci-lint ${lint_version:-?} darwin-arm64 (Makefile); add one" >&2; return 1 ;;
esac
go_tool=$CI_BUILDS_DIR/go-tool-${CI_JOB_ID:-$$}
dl=$CI_PROJECT_DIR/.cache/go/ci-tools # inside the shared Go cache, separate from the module cache
go_tgz=$dl/go$go_version.darwin-arm64.tar.gz
lint_tgz=$dl/golangci-lint-$lint_version-darwin-arm64.tar.gz
mkdir -p "$dl" "$go_tool/golangci-lint"
find "$dl" -type f \( -name 'go*.tar.gz' -o -name 'golangci-lint-*.tar.gz' \) ! -name "${go_tgz##*/}" ! -name "${lint_tgz##*/}" -delete # a version bump drops the old archive
echo "$go_sha256  $go_tgz" | shasum -a 256 -c - >/dev/null 2>&1 || curl -fsSL --retry 3 -o "$go_tgz" "https://go.dev/dl/go$go_version.darwin-arm64.tar.gz"
echo "$go_sha256  $go_tgz" | shasum -a 256 -c - || return 1
tar -C "$go_tool" -xzf "$go_tgz"
echo "$lint_sha256  $lint_tgz" | shasum -a 256 -c - >/dev/null 2>&1 || curl -fsSL --retry 3 -o "$lint_tgz" "https://github.com/golangci/golangci-lint/releases/download/v$lint_version/golangci-lint-$lint_version-darwin-arm64.tar.gz"
echo "$lint_sha256  $lint_tgz" | shasum -a 256 -c - || return 1
tar -C "$go_tool/golangci-lint" -xzf "$lint_tgz" --strip-components=1
export PATH=$go_tool/go/bin:$go_tool/golangci-lint:$PATH GOTOOLCHAIN=local GOPATH=$CI_PROJECT_DIR/.cache/go GOCACHE=$CI_PROJECT_DIR/.cache/go-build
export GOLANGCI_LINT_CACHE=$CI_BUILDS_DIR/golangci-lint-cache-${CI_JOB_ID:-$$}
go version
golangci-lint version

# Sourced by .gitlab-ci.yml .go-setup (`. scripts/ci-go-setup.sh`): the Mac host carries no Go. Installs the
# darwin-arm64 Go toolchain go.mod names and the golangci-lint the Makefile pins (GOLANGCILINT_VERSION), each
# sha256-verified against the table below, into the job's build dir outside the checkout (gofmt and ./... never walk
# it; the runner removes it after the job), and points every Go cache there. A go.mod or Makefile bump without a
# matching row here fails loudly instead of drifting.
go_version=$(sed -n 's/^go \([0-9][0-9.]*\)$/\1/p' go.mod)
lint_version=$(sed -n 's/^GOLANGCILINT_VERSION ?= \([0-9][0-9.]*\)$/\1/p' Makefile)
case "$go_version" in
  1.26.11) go_sha256=e3a42e67a7a8acf450ebada2b074c7ca863000ca514907b7185b45e8f5cdff57 ;;
  *) echo "scripts/ci-go-setup.sh: no sha256 pin for go${go_version:-?} darwin-arm64 (go.mod); add one" >&2; return 1 ;;
esac
case "$lint_version" in
  2.12.1) lint_sha256=393a64ef9b75a5b6c8c8bf8895b8d8208790e6690a43de19a12f3f8bc0e9ad52 ;;
  *) echo "scripts/ci-go-setup.sh: no sha256 pin for golangci-lint ${lint_version:-?} darwin-arm64 (Makefile); add one" >&2; return 1 ;;
esac
go_tool=$CI_BUILDS_DIR/go-tool
mkdir -p "$go_tool/golangci-lint"
curl -fsSL --retry 3 -o "$go_tool/go.tgz" "https://go.dev/dl/go$go_version.darwin-arm64.tar.gz"
echo "$go_sha256  $go_tool/go.tgz" | shasum -a 256 -c -
tar -C "$go_tool" -xzf "$go_tool/go.tgz" && rm "$go_tool/go.tgz"
curl -fsSL --retry 3 -o "$go_tool/lint.tgz" "https://github.com/golangci/golangci-lint/releases/download/v$lint_version/golangci-lint-$lint_version-darwin-arm64.tar.gz"
echo "$lint_sha256  $go_tool/lint.tgz" | shasum -a 256 -c -
tar -C "$go_tool/golangci-lint" -xzf "$go_tool/lint.tgz" --strip-components=1 && rm "$go_tool/lint.tgz"
export PATH=$go_tool/go/bin:$go_tool/golangci-lint:$PATH GOTOOLCHAIN=local GOPATH=$CI_BUILDS_DIR/go-path GOCACHE=$CI_BUILDS_DIR/go-build
export GOLANGCI_LINT_CACHE=$CI_BUILDS_DIR/golangci-lint-cache
go version
golangci-lint version

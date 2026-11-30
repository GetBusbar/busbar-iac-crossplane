# Sourced by .gitlab-ci.yml .go-setup (`. scripts/ci-go-setup.sh`): the Mac host carries no Go. Installs the darwin-arm64
# Go toolchain go.mod names, sha256-verified against the table below, into the job's build dir outside the checkout
# (gofmt and ./... never walk it; the runner removes it after the job), and points every Go cache there. A go.mod bump
# without a matching row here fails loudly instead of drifting.
go_version=$(sed -n 's/^go \([0-9][0-9.]*\)$/\1/p' go.mod)
case "$go_version" in
  1.26.11) go_sha256=e3a42e67a7a8acf450ebada2b074c7ca863000ca514907b7185b45e8f5cdff57 ;;
  *) echo "scripts/ci-go-setup.sh: no sha256 pin for go${go_version:-?} darwin-arm64 (go.mod); add one" >&2; return 1 ;;
esac
go_tool=$CI_BUILDS_DIR/go-tool
mkdir -p "$go_tool"
curl -fsSL --retry 3 -o "$go_tool/go.tgz" "https://go.dev/dl/go$go_version.darwin-arm64.tar.gz"
echo "$go_sha256  $go_tool/go.tgz" | shasum -a 256 -c -
tar -C "$go_tool" -xzf "$go_tool/go.tgz" && rm "$go_tool/go.tgz"
export PATH=$go_tool/go/bin:$PATH GOTOOLCHAIN=local GOPATH=$CI_BUILDS_DIR/go-path GOCACHE=$CI_BUILDS_DIR/go-build
go version

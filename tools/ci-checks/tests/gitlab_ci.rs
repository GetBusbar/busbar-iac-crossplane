//! Shape checks on .gitlab-ci.yml (YAML audit B-SMALL, F253-F261): what the merge gate runs and where its pins live.

use std::fs;
use std::path::{Path, PathBuf};

fn repo() -> PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR")).join("../..")
}

fn ci() -> String {
    fs::read_to_string(repo().join(".gitlab-ci.yml")).unwrap()
}

fn read(path: &str) -> String {
    fs::read_to_string(repo().join(path)).unwrap_or_default()
}

#[test]
fn golangci_lint_runs_with_the_repo_config() {
    // F253: .golangci.yml (gosec, errcheck, errorlint, noctx ...) is enforced on every merge request.
    assert!(
        ci().contains("golangci-lint run"),
        "go-check does not run golangci-lint"
    );
}

#[test]
fn go_setup_lives_in_a_script_that_reads_go_mod() {
    // F257: the toolchain version comes from go.mod and the lint version from the Makefile, with their sha256 pins
    // kept in one script, not hand-copied into the YAML.
    let ci = ci();
    assert!(
        !ci.contains("go.dev/dl/"),
        "the Go toolchain URL is inline in the YAML"
    );
    let setup = read("scripts/ci-go-setup.sh");
    assert!(
        setup.contains("go.mod"),
        "scripts/ci-go-setup.sh does not read go.mod"
    );
    assert!(
        setup.contains("GOLANGCILINT_VERSION"),
        "scripts/ci-go-setup.sh does not read the Makefile lint pin"
    );
}

#[test]
fn go_version_is_printed_once() {
    // F259
    assert_eq!(
        ci().matches("go version").count(),
        0,
        "go version is printed by the setup script"
    );
}

#[test]
fn goflags_is_not_global() {
    // F255: GOFLAGS belongs to the Go job, not the Rust ci-checks job; the stale Kueue comment is gone.
    let ci = ci();
    let globals = ci.split("\nvariables:").nth(1).unwrap_or("");
    let globals = globals.split("\n\n").next().unwrap_or("");
    assert!(!globals.contains("GOFLAGS"), "GOFLAGS is a global variable");
    assert!(
        !ci.contains("Kueue"),
        "the stale Kueue/8Gi comment is still there"
    );
}

#[test]
fn rust_toolchain_is_declared_in_the_repo() {
    // F258: the ci-checks toolchain is a file in the repo, not a host-dependent variable.
    assert!(
        read("tools/ci-checks/rust-toolchain.toml").contains("channel"),
        "tools/ci-checks/rust-toolchain.toml is missing"
    );
    assert!(
        !ci().contains("RUSTUP_TOOLCHAIN"),
        "RUSTUP_TOOLCHAIN is still set in the YAML"
    );
}

#[test]
fn default_branch_pipelines_are_never_auto_cancelled() {
    // F261: every dev commit keeps its result; only merge request pipelines are cancelled by a newer push.
    let ci = ci();
    assert!(
        ci.contains("on_new_commit: none"),
        "a newer dev push can cancel a dev pipeline"
    );
}

#[test]
fn go_setup_is_defined_before_its_job() {
    // F260 (second half): the template and its comment sit above go-check.
    let ci = ci();
    let template = ci.find(".go-setup:").expect(".go-setup template");
    let job = ci.find("\ngo-check:").expect("go-check job");
    assert!(template < job, ".go-setup is defined after go-check");
}

#[test]
fn go_check_reads_the_shared_go_archive() {
    // Owner, 1 Dec: the CI Macs pulled the Go toolchain, golangci-lint and every module from the WAN on each go-check
    // (the slot is wiped after the job). go-check extends busbar-ci's .trusted-go-cache (one archive per go.sum on the
    // MinIO cache, read everywhere, written only by the protected dev push), keeps GOPATH and GOCACHE in its paths, and
    // downloads a tool archive only when the cached copy is missing or fails its sha256.
    let ci = ci();
    assert!(
        ci.contains("file: templates/cache.yml"),
        "busbar-ci templates/cache.yml is not included"
    );
    assert!(
        ci.contains("extends: [.go-setup, .trusted-go-cache]"),
        "go-check does not extend .trusted-go-cache"
    );
    assert_eq!(
        ci.matches("CACHE_POLICY: pull-push").count(),
        1,
        "the go archive is written by more than the dev pipeline (or by none)"
    );
    assert!(
        ci.contains("CACHE_POLICY: pull "),
        "the default CACHE_POLICY is not read-only"
    );
    assert!(
        !ci.contains("gofmt -s -l .)"),
        "gofmt walks the in-checkout cache"
    );
    let setup = read("scripts/ci-go-setup.sh");
    assert!(
        setup.contains("GOPATH=$CI_PROJECT_DIR/.cache/go ")
            && setup.contains("GOCACHE=$CI_PROJECT_DIR/.cache/go-build"),
        "GOPATH and GOCACHE are not the .trusted-go-cache paths"
    );
    assert_eq!(
        setup
            .matches("shasum -a 256 -c - >/dev/null 2>&1 || curl")
            .count(),
        2,
        "a tool archive is downloaded on every job instead of on a cache miss"
    );
    assert!(
        setup.contains("$CI_PROJECT_DIR/.cache/go/pkg/mod/cache/dl"),
        "the tool archives are not kept inside the go archive"
    );
}

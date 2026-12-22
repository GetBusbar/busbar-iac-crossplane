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
    assert!(active_go_lint(&ci()), "go-check does not run golangci-lint");
    assert!(!active_go_lint(
        "go-check:\n  script:\n    # - golangci-lint run ./...\nother:\n  script:\n    - golangci-lint run ./...\n"
    ));
}

fn active_go_lint(pipeline: &str) -> bool {
    let job = pipeline
        .lines()
        .skip_while(|line| *line != "go-check:")
        .skip(1);
    let mut script = false;
    for line in job {
        if line.is_empty() || line.trim_start().starts_with('#') {
            continue;
        }
        if !line.starts_with(' ') {
            break;
        }
        if !line.starts_with("    ") {
            script = line == "  script:";
        } else if script && line.trim() == "- golangci-lint run ./..." {
            return true;
        }
    }
    false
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

fn yaml_lines(yaml: &str) -> impl Iterator<Item = (usize, &str)> {
    yaml.lines().filter_map(|line| {
        let active = line.split_once('#').map_or(line, |(active, _)| active);
        let trimmed = active.trim();
        (!trimmed.is_empty()).then(|| (active.len() - active.trim_start().len(), trimmed))
    })
}

fn default_branch_disables_auto_cancel(yaml: &str) -> bool {
    let mut lines = yaml_lines(yaml);
    let mut workflow = lines
        .by_ref()
        .skip_while(|line| *line != (0, "workflow:"))
        .skip(1)
        .take_while(|(indent, _)| *indent > 0);
    let Some((rules_indent, _)) = workflow.find(|(_, line)| *line == "rules:") else {
        return false;
    };
    let mut rules = workflow
        .take_while(|(indent, _)| *indent > rules_indent)
        .peekable();
    let Some(&(rule_indent, _)) = rules.peek() else {
        return false;
    };
    if !rules.any(|(indent, line)| {
        indent == rule_indent
            && line.strip_prefix("- if:").is_some_and(|condition| {
                condition.trim().trim_matches(['\'', '"'])
                    == "$CI_COMMIT_BRANCH == $CI_DEFAULT_BRANCH"
            })
    }) {
        return false;
    }
    let mut rule = rules.take_while(|(indent, _)| *indent > rule_indent);
    let Some((cancel_indent, _)) =
        rule.find(|(indent, line)| *indent == rule_indent + 2 && *line == "auto_cancel:")
    else {
        return false;
    };
    rule.take_while(|(indent, _)| *indent > cancel_indent)
        .any(|(indent, line)| indent == cancel_indent + 2 && line == "on_new_commit: none")
}

#[test]
fn default_branch_pipelines_are_never_auto_cancelled() {
    assert!(
        default_branch_disables_auto_cancel(&ci()),
        "a newer default-branch push can cancel a default-branch pipeline"
    );
}

#[test]
fn commented_default_branch_auto_cancel_does_not_count() {
    let fixture = r#"
workflow:
  rules:
    - if: '$CI_COMMIT_BRANCH == $CI_DEFAULT_BRANCH'
      # auto_cancel:
      #   on_new_commit: none
    - if: '$CI_PIPELINE_SOURCE == "merge_request_event"'
      auto_cancel:
        on_new_commit: none
"#;
    assert!(!default_branch_disables_auto_cancel(fixture));
    assert!(default_branch_disables_auto_cancel(
        &fixture.replace("      # ", "      ")
    ));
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
        ci.contains("extends: [.go-setup, .trusted-go-cache, .native-check]"),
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
        setup.contains("$CI_PROJECT_DIR/.cache/go/ci-tools"),
        "the tool archives are not kept inside the go archive"
    );
}

#[test]
fn jobs_use_base_runner_tags_without_protected_suffix() {
    let pipeline = ci();
    assert!(!pipeline.contains("protected-unix-guard.yml"));
    assert!(!repo().join(".gitlab/ci/protected-unix-guard.yml").exists());
    assert!(!pipeline.contains("BUSBAR_POOL_SUFFIX"));
    assert!(
        uses_only_base_runner_tags(&pipeline),
        "a job has no runner tag or a retired one"
    );
    assert!(pipeline.contains(".native-check:\n  tags: [\"native\"]"));
    assert!(pipeline.contains("ci-pool-tags:\n  extends: .native-check"));
    assert!(pipeline.contains("sh scripts/check-runner-tag.sh native"));
}

/// Every runner tag the pipeline sets, from inline (`tags: [a, b]`) and block (`- a`) lists.
fn runner_tags(yaml: &str) -> Vec<String> {
    let clean = |tag: &str| tag.trim().trim_matches(['\'', '"']).to_string();
    let mut tags = Vec::new();
    let mut lines = yaml_lines(yaml).peekable();
    while let Some((indent, line)) = lines.next() {
        let Some(value) = line.strip_prefix("tags:").map(str::trim) else {
            continue;
        };
        if value.is_empty() {
            while let Some((_, item)) = lines
                .next_if(|(item_indent, item)| *item_indent >= indent && item.starts_with("- "))
            {
                tags.push(clean(&item[2..]));
            }
        } else {
            let items = value.trim_start_matches('[').trim_end_matches(']');
            tags.extend(items.split(',').map(clean).filter(|tag| !tag.is_empty()));
        }
    }
    tags
}

fn uses_only_base_runner_tags(yaml: &str) -> bool {
    let tags = runner_tags(yaml);
    !tags.is_empty()
        && tags
            .iter()
            .all(|tag| !tag.ends_with("-protected") && tag != "nix")
}

#[test]
fn runner_tags_reads_inline_and_block_lists() {
    for (fixture, expected) in [
        (
            "job:\n  tags: [native, \"big\", 'mac']\n",
            vec!["native", "big", "mac"],
        ),
        (
            "job:\n  tags:\n    - native\n    - \"big\"\n  script:\n    - echo\n",
            vec!["native", "big"],
        ),
        (
            "job:\n  tags:\n  - native\n  script:\n  - echo\nnext:\n  tags: [big]\n",
            vec!["native", "big"],
        ),
        ("job:\n  # tags: [nix]\n  stage: check\n", vec![]),
    ] {
        assert_eq!(runner_tags(fixture), expected, "{fixture}");
    }
}

#[test]
fn retired_runner_tags_are_rejected_in_every_yaml_style() {
    for fixture in [
        "job:\n  tags: [\"native-protected\"]\n",
        "job:\n  tags: [native-protected]\n",
        "job:\n  tags: [native, 'native-protected']\n",
        "job:\n  tags: [\"nix\"]\n",
        "job:\n  tags: ['nix']\n",
        "job:\n  tags: [ nix ]\n",
        "job:\n  tags:\n    - native-protected\n  stage: check\n",
        "job:\n  tags:\n  - native\n  - \"native-protected\"\n  stage: check\n",
        "job:\n  tags:\n    # the old pool\n    - nix\n",
    ] {
        assert!(
            !uses_only_base_runner_tags(fixture),
            "retired runner tag accepted:\n{fixture}"
        );
    }
}

#[test]
fn base_runner_tags_are_accepted_in_every_yaml_style() {
    for fixture in [
        "job:\n  tags: [\"native\"]\n",
        "job:\n  tags: [native]\n",
        "job:\n  tags:\n    - native\n  script:\n    - echo nix\n",
        "job:\n  tags:\n  - native # was native-protected\n  script:\n  - nix\n",
        "job:\n  # tags: [\"native-protected\"]\n  tags: [native]\n",
    ] {
        assert!(
            uses_only_base_runner_tags(fixture),
            "base runner tag rejected:\n{fixture}"
        );
    }
}

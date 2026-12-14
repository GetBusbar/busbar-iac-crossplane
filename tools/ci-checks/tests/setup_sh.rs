//! Runs cluster/test/setup.sh against a fake kubectl and checks what it applies.

use std::fs;
use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::Mutex;

// Serialised: writing an executable and exec'ing it from parallel threads can hit ETXTBSY.
static SERIAL: Mutex<()> = Mutex::new(());

// The fake kubectl records every command line, renders the Secret it is asked to create
// from stdin, and keeps what is applied.
const FAKE_KUBECTL: &str = r#"#!/bin/sh
printf '%s\n' "$*" >> "$CALL_LOG"
namespace=default
if [ "$1" = -n ]; then namespace=$2; shift 2; fi
if [ "$1" = apply ]; then
    printf '%s\n' '---' >> "$MANIFEST_LOG"
    cat >> "$MANIFEST_LOG"
fi
if [ "$1 $2 $3" = 'create secret generic' ]; then
    name=$4
    shift 4
    key=${1#--from-file=}
    key=${key%%=*}
    printf 'kind: Secret\nmetadata:\n  name: %s\n  namespace: %s\nstringData:\n  %s: ' "$name" "$namespace" "$key"
    cat
    printf '\n'
fi
"#;

struct Scratch(PathBuf);

impl Scratch {
    fn new(name: &str) -> Scratch {
        let dir = std::env::temp_dir().join(format!("ci-checks-{}-{}", name, std::process::id()));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        Scratch(dir)
    }
}

impl Drop for Scratch {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.0);
    }
}

fn run_setup(name: &str) -> (String, String) {
    let scratch = Scratch::new(name);
    let root: &Path = &scratch.0;
    let kubectl = root.join("kubectl");
    let manifests = root.join("manifests");
    let calls = root.join("calls");
    fs::write(&kubectl, FAKE_KUBECTL).unwrap();
    fs::set_permissions(&kubectl, fs::Permissions::from_mode(0o700)).unwrap();
    let script = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../cluster/test/setup.sh");
    let output = Command::new("bash")
        .arg(&script)
        .env("KUBECTL", &kubectl)
        .env("MANIFEST_LOG", &manifests)
        .env("CALL_LOG", &calls)
        .env(
            "UPTEST_CLOUD_CREDENTIALS",
            r#"{"endpoint":"https://busbar.test","token":"credential-sentinel"}"#,
        )
        .stdin(Stdio::null())
        .output()
        .unwrap();
    assert!(
        output.status.success(),
        "setup.sh failed: {}",
        String::from_utf8_lossy(&output.stderr)
    );
    (
        fs::read_to_string(&manifests).unwrap(),
        fs::read_to_string(&calls).unwrap(),
    )
}

#[test]
fn provider_groups() {
    let _guard = SERIAL.lock().unwrap_or_else(|e| e.into_inner());
    let (manifests, _) = run_setup("groups");
    assert!(manifests.contains("apiVersion: busbar.crossplane.io/v1beta1"));
    assert!(manifests.contains("apiVersion: busbar.m.crossplane.io/v1beta1"));
    assert!(!manifests.contains("template."));
}

#[test]
fn credentials_stay_off_the_command_line() {
    let _guard = SERIAL.lock().unwrap_or_else(|e| e.into_inner());
    let (manifests, calls) = run_setup("credentials");
    assert!(!calls.contains("credential-sentinel"));
    assert!(manifests.contains("credential-sentinel"));
    assert!(calls.contains("create secret generic provider-secret"));
    assert!(calls.contains("--from-file=credentials=/dev/stdin"));
    let mut documents = manifests.split("---\n").filter(|doc| !doc.is_empty());
    let secret = documents.next().unwrap();
    let name = manifest_value(secret, "  name:");
    let namespace = manifest_value(secret, "  namespace:");
    let key = secret
        .split_once("stringData:\n")
        .unwrap()
        .1
        .split_once(':')
        .unwrap()
        .0
        .trim();
    let configs = documents.collect::<Vec<_>>();
    assert_eq!(configs.len(), 2);
    for config in configs {
        let (_, reference) = config.split_once("    secretRef:\n").unwrap();
        assert_eq!(manifest_value(reference, "      name:"), name);
        assert_eq!(manifest_value(reference, "      namespace:"), namespace);
        assert_eq!(manifest_value(reference, "      key:"), key);
    }
}

fn manifest_value<'a>(document: &'a str, field: &str) -> &'a str {
    document
        .lines()
        .find_map(|line| line.strip_prefix(field))
        .unwrap()
        .trim()
}

#[test]
fn generated_examples_use_namespace_allowed_by_default_config() {
    let _guard = SERIAL.lock().unwrap_or_else(|e| e.into_inner());
    let (manifests, _) = run_setup("allowed-examples");
    let config = manifests
        .split("---\n")
        .find(|doc| {
            doc.lines()
                .any(|line| line == "kind: ClusterProviderConfig")
                && manifest_value(doc, "  name:") == "default"
        })
        .expect("setup must apply ClusterProviderConfig/default");
    let (_, allowlist) = config.split_once("  allowedNamespaces:\n").unwrap();
    let allowed: Vec<_> = allowlist
        .lines()
        .map_while(|line| line.strip_prefix("    - "))
        .collect();
    let dir = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../examples-generated/namespaced/busbar/v1alpha1");
    let mut checked = 0;
    for entry in fs::read_dir(dir).unwrap() {
        let path = entry.unwrap().path();
        if path.extension().and_then(|ext| ext.to_str()) != Some("yaml") {
            continue;
        }
        let example = fs::read_to_string(&path).unwrap();
        assert!(
            !example
                .lines()
                .any(|line| line.starts_with("  providerConfigRef:")),
            "{} must exercise the default provider config",
            path.display()
        );
        let namespace = manifest_value(&example, "  namespace:");
        assert!(
            allowed.contains(&namespace),
            "{} uses namespace {namespace:?}, outside setup allowlist {allowed:?}",
            path.display()
        );
        checked += 1;
    }
    assert!(
        checked >= 3,
        "expected the Config, Hook, and VirtualKey examples"
    );
}

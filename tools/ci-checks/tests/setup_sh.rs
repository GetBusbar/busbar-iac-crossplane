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
if [ "$1" = apply ]; then cat >> "$MANIFEST_LOG"; fi
case " $* " in *' create secret '*) printf 'secret-data: '; cat; printf '\n';; esac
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
    // Both provider configs read the key the Secret is created with.
    assert_eq!(manifests.matches("name: provider-secret").count(), 2);
    assert_eq!(manifests.matches("key: credentials").count(), 2);
}

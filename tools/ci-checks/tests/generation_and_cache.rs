use std::fs;
use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};
use std::process::{Command, Output};
use std::sync::Mutex;

// Serialised: writing an executable and exec'ing it from parallel threads can hit ETXTBSY.
static SERIAL: Mutex<()> = Mutex::new(());

struct Fixture(PathBuf);

impl Fixture {
    fn new(name: &str) -> Self {
        let root =
            std::env::temp_dir().join(format!("busbar-fixture-{name}-{}", std::process::id()));
        fs::create_dir(&root).unwrap();
        Self(root)
    }

    fn write(&self, name: &str, content: &str) {
        let path = self.0.join(name);
        fs::create_dir_all(path.parent().unwrap()).unwrap();
        fs::write(path, content).unwrap();
    }

    fn executable(&self, name: &str, content: &str) {
        self.write(name, content);
        fs::set_permissions(self.0.join(name), fs::Permissions::from_mode(0o700)).unwrap();
    }

    fn run(&self, args: &[&str]) -> Output {
        let path = std::env::var_os("PATH").unwrap();
        let mut entries = vec![self.0.join("bin")];
        entries.extend(std::env::split_paths(&path));
        Command::new("bash")
            .args(args)
            .current_dir(&self.0)
            .env("PATH", std::env::join_paths(entries).unwrap())
            .env("TMPDIR", &self.0)
            .env("CI_PROJECT_DIR", &self.0)
            .env("CI_BUILDS_DIR", self.0.join("builds"))
            .env("TERRAFORM_PROVIDER_SCHEMA", self.0.join("new-schema.json"))
            .output()
            .unwrap()
    }
}

impl Drop for Fixture {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.0);
    }
}

fn repo_file(name: &str) -> String {
    fs::read_to_string(
        Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../..")
            .join(name),
    )
    .unwrap()
}

fn generation_fixture(name: &str) -> Fixture {
    let fixture = Fixture::new(name);
    fixture.write("scripts/generate.sh", &repo_file("scripts/generate.sh"));
    for file in [
        "apis/register.go",
        "internal/controller/controller.go",
        "examples-generated/previous.yaml",
        "go.mod",
        "go.sum",
        "cmd/main.go",
        "hack/boilerplate.go.txt",
        "config/provider-metadata.yaml",
        "config/schema.json",
    ] {
        fixture.write(file, "previous\n");
    }
    fixture.write("new-schema.json", "new schema\n");
    fixture.write("package/.keep", "");
    fixture.executable(
        "bin/go",
        r#"#!/bin/sh
case "$*" in
    *cmd/scraper*) printf 'generated metadata\n' > ../config/provider-metadata.yaml ;;
    *cmd/generator*) mkdir -p ../examples-generated
                     printf 'generated example\n' > ../examples-generated/new.yaml ;;
    *controller-gen*) printf 'generated CRD\n' > ../package/crds/new.yaml ;;
esac
"#,
    );
    fixture
}

#[test]
fn generation_recreates_a_missing_output() {
    let _guard = SERIAL.lock().unwrap_or_else(|e| e.into_inner());
    let fixture = generation_fixture("generation-missing");
    let output = fixture.run(&["scripts/generate.sh", "provider", "docs"]);
    assert!(output.status.success(), "{output:?}");
    assert_eq!(
        fs::read_to_string(fixture.0.join("package/crds/new.yaml")).unwrap(),
        "generated CRD\n"
    );
    assert_eq!(
        fs::read_to_string(fixture.0.join("config/schema.json")).unwrap(),
        "new schema\n"
    );
}

#[test]
fn generation_rollback_removes_new_output_and_restores_backups() {
    let _guard = SERIAL.lock().unwrap_or_else(|e| e.into_inner());
    let fixture = generation_fixture("generation-rollback");
    fixture.executable(
        "bin/mv",
        r#"#!/bin/sh
case "$1" in
    */previous/*) ;;
    */busbar-generation.*/config/schema.json)
        echo 'forced installation failure' >&2
        exit 1 ;;
esac
exec /bin/mv "$@"
"#,
    );
    let output = fixture.run(&["scripts/generate.sh", "provider", "docs"]);
    assert!(!output.status.success());
    assert!(String::from_utf8_lossy(&output.stderr).contains("forced installation failure"));
    assert!(!fixture.0.join("package/crds").exists());
    assert!(!fixture.0.join("examples-generated/new.yaml").exists());
    for file in [
        "apis/register.go",
        "internal/controller/controller.go",
        "examples-generated/previous.yaml",
        "config/provider-metadata.yaml",
        "config/schema.json",
    ] {
        assert_eq!(
            fs::read_to_string(fixture.0.join(file)).unwrap(),
            "previous\n"
        );
    }
}

#[test]
fn tool_archive_pruning_preserves_module_downloads() {
    let _guard = SERIAL.lock().unwrap_or_else(|e| e.into_inner());
    let fixture = Fixture::new("go-tool-cache");
    fixture.write(
        "scripts/ci-go-setup.sh",
        &repo_file("scripts/ci-go-setup.sh"),
    );
    fixture.write("go.mod", &repo_file("go.mod"));
    fixture.write("Makefile", &repo_file("Makefile"));
    let modules = [
        ".cache/go/pkg/mod/cache/download/example.com/module/@v/v1.0.0.zip",
        ".cache/go/pkg/mod/cache/dl/example.com/module/@v/v1.0.0.zip",
    ];
    for path in modules {
        fixture.write(path, "module archive");
    }
    let obsolete = [
        ".cache/go/ci-tools/go0.0.0.darwin-arm64.tar.gz",
        ".cache/go/ci-tools/golangci-lint-0.0.0-darwin-arm64.tar.gz",
    ];
    for path in obsolete {
        fixture.write(path, "old tool");
    }
    fixture.write(".cache/go/ci-tools/unrelated.zip", "other archive");
    for tool in ["shasum", "tar", "go", "golangci-lint"] {
        fixture.executable(&format!("bin/{tool}"), "#!/bin/sh\nexit 0\n");
    }
    fixture.executable(
        "bin/curl",
        "#!/bin/sh\necho 'unexpected network access' >&2\nexit 1\n",
    );

    let output = fixture.run(&["-ec", ". scripts/ci-go-setup.sh"]);
    assert!(output.status.success(), "{output:?}");
    for path in modules {
        assert_eq!(
            fs::read_to_string(fixture.0.join(path)).unwrap(),
            "module archive"
        );
    }
    for path in obsolete {
        assert!(!fixture.0.join(path).exists(), "old tool retained: {path}");
    }
    assert!(fixture.0.join(".cache/go/ci-tools/unrelated.zip").exists());
}

fn terraform_recipe(makefile: &str) -> Vec<&str> {
    makefile
        .lines()
        .skip_while(|line| !line.starts_with("$(TERRAFORM):"))
        .skip(1)
        .take_while(|line| line.starts_with('\t'))
        .collect()
}

/// The value a Makefile variable or a Dockerfile ARG called `name` is set to.
fn assigned<'a>(text: &'a str, name: &str) -> Option<&'a str> {
    text.lines().find_map(|line| {
        let line = line.strip_prefix("ARG ").unwrap_or(line);
        let (key, value) = line.split_once('=')?;
        (key.trim_end_matches([':', '?', ' ']) == name).then(|| value.trim())
    })
}

#[test]
fn host_terraform_is_checked_between_download_and_unpack() {
    let makefile = repo_file("Makefile");
    let recipe = terraform_recipe(&makefile);
    let position = |needle: &str| recipe.iter().position(|line| line.contains(needle));
    let download = position("curl ").expect("the recipe does not download Terraform");
    let unpack = position("unzip ").expect("the recipe does not unpack Terraform");
    let check = position("shasum -a 256 -c").expect("the recipe does not check a SHA-256");
    assert!(
        download < check && check < unpack,
        "the SHA-256 check is not between the download and the unpack"
    );
}

#[test]
fn host_terraform_digests_are_pinned_for_every_platform() {
    let makefile = repo_file("Makefile");
    for platform in ["darwin_amd64", "darwin_arm64", "linux_amd64", "linux_arm64"] {
        let pin = assigned(&makefile, &format!("TERRAFORM_SHA256_{platform}"))
            .unwrap_or_else(|| panic!("no Terraform digest for {platform}"));
        assert!(
            pin.len() == 64 && pin.bytes().all(|b| b.is_ascii_hexdigit()),
            "{platform} pin is not a SHA-256 digest: {pin}"
        );
    }
    let dockerfile = repo_file("cluster/images/provider-busbar/Dockerfile");
    for (host, image) in [
        ("linux_amd64", "LINUX_AMD64"),
        ("linux_arm64", "LINUX_ARM64"),
    ] {
        let expected = assigned(&dockerfile, &format!("TERRAFORM_SHA256_{image}"));
        assert!(expected.is_some(), "the Dockerfile has no {image} pin");
        assert_eq!(
            assigned(&makefile, &format!("TERRAFORM_SHA256_{host}")),
            expected,
            "the Makefile and the Dockerfile pin different {host} archives"
        );
    }
}

/// Runs the real Makefile recipe with stubbed downloads. The downloaded archive is the text "bogus zip".
fn install_terraform(fixture: &Fixture, make_args: &str) -> Output {
    fixture.write("Makefile", &repo_file("Makefile"));
    fixture.executable(
        "bin/curl",
        r#"#!/bin/sh
while [ "$#" -gt 1 ]; do
    if [ "$1" = -o ]; then printf 'bogus zip' > "$2"; exit 0; fi
    shift
done
exit 1
"#,
    );
    fixture.executable(
        "bin/unzip",
        r#"#!/bin/sh
printf '%s\n' "$*" >> "$TMPDIR/unzip-calls"
while [ "$#" -gt 1 ]; do
    if [ "$1" = -d ]; then printf 'terraform\n' > "$2/terraform"; exit 0; fi
    shift
done
exit 1
"#,
    );
    let command = format!(
        "make -f Makefile TERRAFORM_VERSION=1.5.7 TOOLS_HOST_DIR=\"$TMPDIR/tools\" INFO=true OK=true {make_args} \"$TMPDIR/tools/terraform-1.5.7\""
    );
    fixture.run(&["-ec", &command])
}

#[test]
fn host_terraform_without_a_matching_digest_is_never_unpacked() {
    let _guard = SERIAL.lock().unwrap_or_else(|e| e.into_inner());
    for (name, make_args) in [
        ("terraform-mismatch", "SAFEHOST_PLATFORM=linux_amd64"),
        ("terraform-unpinned", "SAFEHOST_PLATFORM=plan9_amd64"),
    ] {
        let fixture = Fixture::new(name);
        let output = install_terraform(&fixture, make_args);
        assert!(!output.status.success(), "{name}: {output:?}");
        assert!(
            !fixture.0.join("unzip-calls").exists(),
            "{name}: an unverified archive was unpacked"
        );
        assert!(
            !fixture.0.join("tools/terraform-1.5.7").exists(),
            "{name}: an unverified binary was installed"
        );
    }
}

#[test]
fn host_terraform_with_the_pinned_digest_is_installed() {
    let _guard = SERIAL.lock().unwrap_or_else(|e| e.into_inner());
    let fixture = Fixture::new("terraform-match");
    let output = install_terraform(
        &fixture,
        "SAFEHOST_PLATFORM=linux_amd64 TERRAFORM_SHA256_linux_amd64=1788fc95eba097d6b2320c11995d41703259ff591431f37e41d60990a1e16bf8",
    );
    assert!(output.status.success(), "{output:?}");
    assert!(fixture.0.join("tools/terraform-1.5.7").exists());
}

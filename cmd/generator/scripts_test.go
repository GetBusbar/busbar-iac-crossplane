package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenerationKeepsPublishedOutputsIfMethodGenerationFails(t *testing.T) {
	dir := t.TempDir()
	for _, folder := range []string{"apis", "cmd", "config", "hack", "internal/controller", "package/crds", "scripts", "examples-generated", "bin"} {
		if err := os.MkdirAll(filepath.Join(dir, folder), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"go.mod", "go.sum", "config/provider-metadata.yaml", "config/schema.json", "apis/register.go", "apis/zz_previous.go", "internal/controller/zz_previous.go", "package/crds/previous.yaml", "examples-generated/previous.yaml"} {
		writeFixture(t, filepath.Join(dir, file), "previous output\n")
	}
	writeFixture(t, filepath.Join(dir, "bin", "go"), `#!/bin/sh
case "$*" in
    *cmd/scraper*) printf 'new metadata\n' > ../config/provider-metadata.yaml ;;
    *controller-gen*) printf 'new schema\n' > ../package/crds/new.yaml ;;
    *generate-methodsets*) echo 'fixture method generation failure' >&2; exit 1 ;;
esac
`)
	script, err := os.ReadFile(filepath.Join("..", "..", "scripts", "generate.sh"))
	if err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(dir, "scripts", "generate.sh")
	writeFixture(t, scriptPath, string(script))
	t.Setenv("PATH", filepath.Join(dir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMPDIR", dir)
	writeFixture(t, filepath.Join(dir, "new-schema.json"), "new Terraform schema\n")
	t.Setenv("TERRAFORM_PROVIDER_SCHEMA", filepath.Join(dir, "new-schema.json"))
	command := exec.CommandContext(context.Background(), "bash", scriptPath, "getbusbar/busbar", dir)
	out, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "fixture method generation failure") {
		t.Fatalf("generation result = %v, %s", err, out)
	}
	for _, file := range []string{"config/provider-metadata.yaml", "config/schema.json", "apis/zz_previous.go", "internal/controller/zz_previous.go", "package/crds/previous.yaml", "examples-generated/previous.yaml"} {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil || string(data) != "previous output\n" {
			t.Errorf("generation changed %s: %q (%v)", file, data, err)
		}
	}
}

func TestFormatGatePropagatesCommandFailures(t *testing.T) {
	script := filepath.Join("..", "..", "scripts", "check-go-format.sh")
	for _, tc := range []struct {
		name      string
		enumerate string
		format    string
		wantError bool
	}{
		{"clean", `printf 'source.go\000'`, "exit 0", false},
		{"unformatted", `printf 'source.go\000'`, "echo source.go", true},
		{"formatter error", `printf 'source.go\000'`, "exit 2", true},
		{"enumeration error", `printf 'source.go\000'; exit 2`, "exit 0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFixture(t, filepath.Join(dir, "git"), "#!/bin/sh\n"+tc.enumerate+"\n")
			writeFixture(t, filepath.Join(dir, "gofmt"), "#!/bin/sh\n"+tc.format+"\n")
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			cmd := exec.CommandContext(context.Background(), "bash", script)
			if output, err := cmd.CombinedOutput(); (err != nil) != tc.wantError {
				t.Fatalf("format result = %v, output %s", err, output)
			}
		})
	}
}

func writeFixture(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o700); err != nil {
		t.Fatal(err)
	}
}

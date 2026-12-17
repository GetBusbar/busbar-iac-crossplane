package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The committed generated sources must be exactly what fixGeneratedResources produces,
// so that `make generate` and the checked-in tree agree.
func TestCommittedSourcesHaveGeneratedResourceFixes(t *testing.T) {
	for _, scope := range []string{scopeCluster, scopeNamespaced} {
		replacements := generatedResourceReplacements(scope)
		if scope == scopeNamespaced {
			replacements = append(replacements, managedMethodReplacements()...)
		}
		for _, r := range replacements {
			path := filepath.Join("..", "..", "apis", scope, "busbar", "v1alpha1", r.file)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), r.old) && !strings.Contains(r.new, r.old) {
				t.Errorf("%s still holds unfixed generator output:\n%s", path, r.old)
			}
			if n := strings.Count(string(data), r.new); n != r.count {
				t.Errorf("%s holds %d fixed fragments; want %d:\n%s", path, n, r.count, r.new)
			}
		}
	}
}

func TestFixGeneratedResourcesRejectsChangedGeneratorOutput(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "apis", scopeCluster, "busbar", "v1alpha1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	original := "package v1alpha1\n"
	if err := os.WriteFile(filepath.Join(dir, "zz_config_types.go"), []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	err := fixGeneratedResources(root)
	if err == nil || !strings.Contains(err.Error(), "generated resource contract changed") {
		t.Fatalf("fixGeneratedResources() error = %v; want contract error", err)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "zz_config_types.go")); string(data) != original {
		t.Fatal("unmatched generator output was rewritten")
	}
}

// Reversing the committed rewrites yields the raw generator output; fixing that
// again must reproduce the committed sources byte for byte.
func TestFixGeneratedResourcesReproducesCommittedSources(t *testing.T) {
	root := t.TempDir()
	want := map[string]string{}
	for _, scope := range []string{scopeCluster, scopeNamespaced} {
		dir := filepath.Join(root, "apis", scope, "busbar", "v1alpha1")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		raw := map[string]string{}
		replacements := generatedResourceReplacements(scope)
		if scope == scopeNamespaced {
			replacements = append(replacements, managedMethodReplacements()...)
		}
		for _, r := range replacements {
			if _, ok := raw[r.file]; !ok {
				data, err := os.ReadFile(filepath.Join("..", "..", "apis", scope, "busbar", "v1alpha1", r.file))
				if err != nil {
					t.Fatal(err)
				}
				want[filepath.Join(dir, r.file)] = string(data)
				raw[r.file] = string(data)
			}
		}
		for i := len(replacements) - 1; i >= 0; i-- {
			r := replacements[i]
			raw[r.file] = strings.ReplaceAll(raw[r.file], r.new, r.old)
		}
		for file, data := range raw {
			if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := fixGeneratedResources(root); err != nil {
		t.Fatal(err)
	}
	if err := fixGeneratedManagedMethods(root); err != nil {
		t.Fatal(err)
	}
	for path, data := range want {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != data {
			t.Errorf("%s differs from the committed source after fixGeneratedResources", path)
		}
	}
}

func TestFixGeneratedExampleNamespacesReproducesCommittedExamples(t *testing.T) {
	for _, kind := range []string{"config", "hook", "virtualkey"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join("..", "..", "examples-generated", scopeNamespaced, "busbar", "v1alpha1", kind+".yaml")
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			const namespace = "\n  namespace: default\n"
			raw := strings.Replace(string(want), namespace, "\n  namespace: crossplane-system\n", 1)
			if raw == string(want) {
				t.Fatal("committed example has no default namespace")
			}
			fixture := filepath.Join(t.TempDir(), kind+".yaml")
			if err := os.WriteFile(fixture, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := setExampleNamespace(fixture); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(fixture)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("example differs after namespace fix: %s (%v)", got, err)
			}
		})
	}
}

// Generation runs from apis/, while WORK_DIR can point outside the repository.
// The scraper must consume the same absolute checkout path as source acquisition.
func TestScraperUsesExportedProviderWorkingDirectory(t *testing.T) {
	makefile, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	const checkout = "TERRAFORM_PROVIDER_WORKDIR"
	const absoluteCheckout = "$(abspath $(WORK_DIR)/$(TERRAFORM_PROVIDER_SOURCE))"
	exported := false
	for _, line := range strings.Split(string(makefile), "\n") {
		if strings.TrimSpace(line) == "export "+checkout+" := "+absoluteCheckout ||
			strings.TrimSpace(line) == "export "+checkout {
			exported = true
		}
	}
	if !strings.Contains(string(makefile), checkout+" := "+absoluteCheckout) {
		t.Fatal("provider checkout must be absolute and derive from WORK_DIR so custom work directories survive the apis/ working directory")
	}
	if !exported {
		t.Fatal("provider checkout must be exported for go:generate environment expansion")
	}
	generate, err := os.ReadFile(filepath.Join("..", "..", "apis", "generate.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(generate), "\n") {
		if strings.HasPrefix(line, "//go:generate ") && strings.Contains(line, "scripts/generate.sh ") {
			if !strings.Contains(line, "${"+checkout+"}/${TERRAFORM_DOCS_PATH}") {
				t.Fatalf("scraper must read the exported checkout rather than assume .work: %s", line)
			}
			return
		}
	}
	t.Fatal("missing scraper generation directive")
}

func TestCommittedNamespacedHookControllerUsesNamespacedExternalName(t *testing.T) {
	path := filepath.Join("..", "..", "internal", "controller", scopeNamespaced, "busbar", "hook", "zz_controller.go")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range namespacedHookControllerReplacements() {
		if strings.Contains(string(data), r.old) {
			t.Errorf("%s still holds unfixed generator output: %s", path, r.old)
		}
		if n := strings.Count(string(data), r.new); n != r.count {
			t.Errorf("%s holds %d fixed fragments; want %d: %s", path, n, r.count, r.new)
		}
	}
}

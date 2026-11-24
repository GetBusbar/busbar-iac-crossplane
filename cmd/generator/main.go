package main

import (
	"bytes"
	"fmt"
	"go/format"
	"os"
	"path/filepath"
	"strings"

	"github.com/crossplane/upjet/v2/pkg/pipeline"

	"github.com/GetBusbar/provider-busbar/config"
)

func main() {
	if len(os.Args) < 2 || os.Args[1] == "" {
		panic("root directory is required to be given as argument")
	}
	rootDir := os.Args[1]
	absRootDir, err := filepath.Abs(rootDir)
	if err != nil {
		panic(fmt.Sprintf("cannot calculate the absolute path with %s: %v", rootDir, err))
	}
	pipeline.Run(config.GetProvider(), config.GetProviderNamespaced(), absRootDir)
	if err := fixSecretInit(absRootDir); err != nil {
		panic(err)
	}
}

// replacement is one exact rewrite of generated source, expected count times.
type replacement struct {
	file, old, new string
	count          int
}

// fixSecretInit bridges the upstream generator's sensitive init fields to its
// Terraform lifecycle calculation. Secret values remain in Kubernetes Secrets;
// only field presence is exposed before Upjet resolves sensitive parameters.
// Keep this after pipeline.Run and before controller-gen so CRDs and deep copies
// are generated from the corrected optional selector shape.
func fixSecretInit(root string) error {
	for _, scope := range []string{"cluster", "namespaced"} {
		dir := filepath.Join(root, "apis", scope, "busbar", "v1alpha1")
		for _, r := range secretInitReplacements(scope) {
			path := filepath.Join(dir, r.file)
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			old := []byte(r.old)
			if n := bytes.Count(data, old); n != r.count {
				return fmt.Errorf("secret init generator contract changed in %s: expected %d matches, got %d", path, r.count, n)
			}
			data, err = format.Source(bytes.ReplaceAll(data, old, []byte(r.new)))
			if err != nil {
				return fmt.Errorf("cannot format %s after secret init rewrite: %w", path, err)
			}
			if err := os.WriteFile(path, data, 0644); err != nil {
				return err
			}
		}
	}
	return nil
}

// secretInitReplacements lists the rewrites for one API scope. Config's
// document is required, so its selector also becomes optional in forProvider
// when initProvider supplies it; Hook settings are optional already.
func secretInitReplacements(scope string) []replacement {
	selector := "v1.SecretKeySelector"
	if scope == "namespaced" {
		selector = "v1.LocalSecretKeySelector"
	}
	oldRule := "|| has(self.forProvider.documentSecretRef)"
	replacements := []replacement{
		{"zz_config_types.go", "DocumentSecretRef " + selector + " `json:\"documentSecretRef\" tf:\"-\"`", "DocumentSecretRef *" + selector + " `json:\"documentSecretRef,omitempty\" tf:\"-\"`", 2},
		{"zz_config_types.go", oldRule, oldRule + " || (has(self.initProvider) && has(self.initProvider.documentSecretRef))", 1},
		{"zz_config_types.go", "spec.forProvider.documentSecretRef is a required parameter", "spec.forProvider.documentSecretRef or spec.initProvider.documentSecretRef is required", 1},
	}
	for _, kind := range []struct{ file, ref, attribute string }{
		{"zz_config_terraformed.go", "DocumentSecretRef", "document"},
		{"zz_hook_terraformed.go", "SettingsSecretRef", "settings"},
	} {
		for _, field := range []string{"ForProvider", "InitProvider"} {
			old, new := presenceMarker(field, kind.ref, kind.attribute)
			replacements = append(replacements, replacement{kind.file, old, new, 1})
		}
	}
	return replacements
}

// presenceMarker returns the generated parameter conversion for one spec
// field and its replacement, which marks a set Secret reference as present.
func presenceMarker(field, ref, attribute string) (string, string) {
	old := "p, err := json.TFParser.Marshal(tr.Spec." + field + `)
 if err != nil {
  return nil, err
 }
 base := map[string]any{}
 return base, json.TFParser.Unmarshal(p, &base)`
	new := "p, err := json.TFParser.Marshal(tr.Spec." + field + `)
 if err != nil {
  return nil, err
 }
 base := map[string]any{}
 if err := json.TFParser.Unmarshal(p, &base); err != nil {
  return nil, err
 }
 // Upjet computes ignore_changes before resolving Secret references.
 // Represent presence only; sensitive resolution replaces this marker.
 if tr.Spec.` + field + "." + ref + ` != nil {
  base["` + attribute + `"] = ""
 }
 return base, nil`
	return normalize(old), normalize(new)
}

// normalize formats a function-body fragment with the indentation gofmt uses.
func normalize(body string) string {
	b, err := format.Source([]byte("package generated\nfunc f() {\n" + body + "\n}"))
	if err != nil {
		panic(err)
	}
	formatted := string(b)
	start := strings.Index(formatted, "{\n") + 2
	return strings.TrimSuffix(formatted[start:], "}\n")
}

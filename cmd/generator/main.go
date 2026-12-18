package main

import (
	"bytes"
	"fmt"
	"go/format"
	"os"
	"path/filepath"
	"strings"

	"github.com/crossplane/upjet/v2/pkg/pipeline"

	"github.com/GetBusbar/busbar-iac-crossplane/config"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		panic(err)
	}
}

func run(args []string) error {
	postAngryjet := len(args) > 0 && args[0] == "--post-angryjet"
	if postAngryjet {
		args = args[1:]
	}
	if len(args) == 0 || args[0] == "" {
		return fmt.Errorf("root directory is required to be given as argument")
	}
	absRootDir, err := filepath.Abs(args[0])
	if err != nil {
		return fmt.Errorf("cannot calculate the absolute path with %s: %w", args[0], err)
	}
	if postAngryjet {
		return fixGeneratedManagedMethods(absRootDir)
	}
	pipeline.Run(config.GetProvider(), config.GetProviderNamespaced(), absRootDir)
	if err := fixGeneratedResources(absRootDir); err != nil {
		return err
	}
	return fixGeneratedWiring(absRootDir)
}

// replacement is one exact rewrite of generated source, expected count times.
type replacement struct {
	file, old, new string
	count          int
}

// fixGeneratedResources preserves sensitive-field presence and list
// semantics across the upstream generator's Kubernetes and Terraform conversions.
// Keep this after pipeline.Run and before controller-gen so generated APIs agree.
func fixGeneratedResources(root string) error {
	for _, scope := range []string{scopeCluster, scopeNamespaced} {
		dir := filepath.Join(root, "apis", scope, "busbar", "v1alpha1")
		if err := fixGeneratedScope(dir, generatedResourceReplacements(scope)); err != nil {
			return err
		}
	}
	return nil
}

// fixGeneratedScope applies one scope's replacements. The files are opened through an os.Root on the generated
// API directory, so a replacement can only ever read or write a file inside it.
func fixGeneratedScope(dir string, replacements []replacement) error {
	generated, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	err = applyReplacements(generated, dir, replacements)
	if closeErr := generated.Close(); err == nil {
		err = closeErr
	}
	return err
}

// applyReplacements rewrites each file in place. The files already exist, so the mode passed to WriteFile is
// used only if one were created, and then it is owner-only.
func applyReplacements(generated *os.Root, dir string, replacements []replacement) error {
	for _, r := range replacements {
		path := filepath.Join(dir, r.file)
		data, err := generated.ReadFile(r.file)
		if err != nil {
			return err
		}
		old := []byte(r.old)
		if n := bytes.Count(data, old); n != r.count {
			return fmt.Errorf("generated resource contract changed in %s: expected %d matches, got %d", path, r.count, n)
		}
		data, err = format.Source(bytes.ReplaceAll(data, old, []byte(r.new)))
		if err != nil {
			return fmt.Errorf("cannot format %s after generated resource rewrite: %w", path, err)
		}
		if err := generated.WriteFile(r.file, data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// generatedResourceReplacements lists the exact generated-source corrections for one API scope.
func generatedResourceReplacements(scope string) []replacement {
	selector := "v1.SecretKeySelector"
	if scope == "namespaced" {
		selector = "v1.LocalSecretKeySelector"
	}
	oldRule := "|| has(self.forProvider.documentSecretRef)"
	replacements := make([]replacement, 0, 28)
	replacements = append(replacements,
		replacement{"zz_config_types.go", "DocumentSecretRef " + selector + " `json:\"documentSecretRef\" tf:\"-\"`", "DocumentSecretRef *" + selector + " `json:\"documentSecretRef,omitempty\" tf:\"-\"`", 2},
		replacement{"zz_config_types.go", oldRule, oldRule + " || (has(self.initProvider) && has(self.initProvider.documentSecretRef))", 1},
		replacement{"zz_config_types.go", "spec.forProvider.documentSecretRef is a required parameter", "spec.forProvider.documentSecretRef or spec.initProvider.documentSecretRef is required", 1},
	)
	for _, field := range []string{"ForProvider", "InitProvider"} {
		old, new := presenceMarker(field, "DocumentSecretRef", "document")
		replacements = append(replacements, replacement{"zz_config_terraformed.go", old, new, 1})
	}
	for _, setter := range []struct{ target, typ string }{
		{"tr.Status.AtProvider", "VirtualKeyObservation"},
		{"tr.Spec.ForProvider", "VirtualKeyParameters"},
	} {
		old := "return json.TFParser.Unmarshal(p, &" + setter.target + ")"
		new := "var next " + setter.typ + "\nif err := json.TFParser.Unmarshal(p, &next); err != nil {\n\treturn err\n}\n" + setter.target + " = next\nreturn nil"
		replacements = append(replacements, replacement{"zz_virtualkey_terraformed.go", normalize(old), normalize(new), 1})
	}
	replacements = append(replacements, collectionReplacements("virtualkey", []collectionField{
		{"AllowedPools", "allowedPools", "allowed_pools", "[]any{}", "Preserve explicitly configured pool lists, including an explicit empty list."},
		{"Labels", "labels", "labels", "map[string]any{}", "Preserve explicitly configured label maps, including an explicit empty map."},
	}, "")...)
	replacements = append(replacements, collectionReplacements("hook", []collectionField{
		{"Phase", "phase", "phase", "[]any{}", "Preserve explicitly configured stages, including the empty all-stages list."},
	}, "SettingsSecretRef")...)
	replacements = append(replacements, mergedParametersReplacements()...)
	replacements = append(replacements, lifecycleReplacements(scope)...)
	if scope == scopeNamespaced {
		replacements = append(replacements, providerConfigReferenceReplacements()...)
	}
	return replacements
}

func mergedParametersReplacements() []replacement {
	old := `err = mergo.Merge(&params, initParams, mergo.WithSliceDeepCopy, func(c *mergo.Config) {
	c.Overwrite = false
})`
	new := `// Keep explicit zero-valued forProvider fields (false, 0, "") from being overwritten by mergo's empty-value check.
for k := range params {
	delete(initParams, k)
}
err = mergo.Merge(&params, initParams, mergo.WithSliceDeepCopy, func(c *mergo.Config) {
	c.Overwrite = false
})`
	oldNorm, newNorm := normalize(old), normalize(new)
	files := []string{"zz_config_terraformed.go", "zz_hook_terraformed.go", "zz_virtualkey_terraformed.go"}
	replacements := make([]replacement, 0, len(files))
	for _, file := range files {
		replacements = append(replacements, replacement{file, oldNorm, newNorm, 1})
	}
	return replacements
}

func fixGeneratedManagedMethods(root string) error {
	dir := filepath.Join(root, "apis", scopeNamespaced, "busbar", "v1alpha1")
	generated, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = generated.Close() }()
	for _, r := range managedMethodReplacements() {
		data, readErr := generated.ReadFile(r.file)
		if readErr != nil {
			return readErr
		}
		if bytes.Count(data, []byte(r.new)) == r.count && bytes.Count(data, []byte(r.old)) == 0 {
			continue
		}
		if err := applyReplacements(generated, dir, []replacement{r}); err != nil {
			return err
		}
	}
	return nil
}

func managedMethodReplacements() []replacement {
	const managed = "zz_generated.managed.go"
	return []replacement{
		{managed, "return mg.Spec.ProviderConfigReference", "return (*xpv1.ProviderConfigReference)(mg.Spec.ProviderConfigReference)", 3},
		{managed, "mg.Spec.ProviderConfigReference = r", "mg.Spec.ProviderConfigReference = (*ProviderConfigReference)(r)", 3},
	}
}

func providerConfigReferenceReplacements() []replacement {
	files := []string{"zz_config_types.go", "zz_hook_types.go", "zz_virtualkey_types.go"}
	replacements := make([]replacement, 0, 2*len(files))
	const (
		oldV2Import = "\tv1 \"github.com/crossplane/crossplane-runtime/v2/apis/common/v1\"\n\tv2 \"github.com/crossplane/crossplane-runtime/v2/apis/common/v2\"\n)"
		newV2Import = "\tv1 \"github.com/crossplane/crossplane-runtime/v2/apis/common/v1\"\n)"
	)
	for _, file := range files {
		replacements = append(replacements,
			replacement{file, oldV2Import, newV2Import, 1},
			replacement{file, "v2.ManagedResourceSpec", "ManagedResourceSpec", 1},
		)
	}
	return replacements
}

func fixGeneratedWiring(root string) error {
	for _, scope := range []string{scopeCluster, scopeNamespaced} {
		for _, kind := range []string{"config", "hook", "virtualkey"} {
			dir := filepath.Join(root, "internal", "controller", scope, "busbar", kind)
			if err := fixGeneratedScope(dir, append(controllerReplacements(), gatedControllerReplacements(kind)...)); err != nil {
				return err
			}
			if scope == scopeNamespaced && kind == "hook" {
				if err := fixGeneratedScope(dir, namespacedHookControllerReplacements()); err != nil {
					return err
				}
			}
			if scope == scopeNamespaced {
				example := filepath.Join(root, "examples-generated", scope, "busbar", "v1alpha1", kind+".yaml")
				if err := setExampleNamespace(example); err != nil {
					return err
				}
			}
		}
		example := filepath.Join(root, "examples-generated", scope, "busbar", "v1alpha1", "virtualkey.yaml")
		if err := addExampleConnectionSecret(example, scope); err != nil {
			return err
		}
	}
	return nil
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

type collectionField struct {
	goField, jsonField, tfField, emptyLiteral, comment string
}

// collectionReplacements preserves nil versus empty lists/maps in both serialization
// formats. Init conversion returns effective defaults for every Upjet merge path.
// Sensitive presence markers share the same conversion rewrite to avoid overlap.
func collectionReplacements(kind string, fields []collectionField, secretRef string) []replacement {
	replacements := make([]replacement, 0, len(fields)+3)
	for _, f := range fields {
		replacements = append(replacements, replacement{"zz_" + kind + "_types.go", `json:"` + f.jsonField + `,omitempty"`, `json:"` + f.jsonField + `,omitzero"`, 3})
	}
	for _, field := range []struct{ source, variable string }{
		{"Spec.ForProvider", "p"}, {"Spec.InitProvider", "p"}, {"Status.AtProvider", "o"},
	} {
		old := field.variable + ", err := json.TFParser.Marshal(tr." + field.source + `)
 if err != nil {
  return nil, err
 }
 base := map[string]any{}
 return base, json.TFParser.Unmarshal(` + field.variable + `, &base)`
		new := field.variable + ", err := json.TFParser.Marshal(tr." + field.source + `)
 if err != nil {
  return nil, err
 }
 base := map[string]any{}
 if err := json.TFParser.Unmarshal(` + field.variable + `, &base); err != nil {
  return nil, err
 }`
		for _, f := range fields {
			new += `
 // ` + f.comment + `
 if tr.` + field.source + `.` + f.goField + ` != nil && len(tr.` + field.source + `.` + f.goField + `) == 0 {
  base["` + f.tfField + `"] = ` + f.emptyLiteral + `
 }`
			if field.source == "Spec.InitProvider" {
				new += `
 // Init values are defaults; explicit forProvider collections win in every merge path.
 if tr.Spec.ForProvider.` + f.goField + ` != nil {
  delete(base, "` + f.tfField + `")
 }`
			}
		}
		if secretRef != "" && strings.HasPrefix(field.source, "Spec.") {
			new += `
 // Upjet computes ignore_changes before resolving Secret references.
 // Represent presence only; sensitive resolution replaces this marker.
 if tr.` + field.source + `.` + secretRef + ` != nil {
  base["settings"] = ""
 }`
		}
		new += "\n return base, nil"
		replacements = append(replacements, replacement{"zz_" + kind + "_terraformed.go", normalize(old), normalize(new), 1})
	}
	return replacements
}

package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func servedSchema(t *testing.T, file, version string) *apiextensionsv1.JSONSchemaProps {
	t.Helper()
	var crd apiextensionsv1.CustomResourceDefinition
	readYAML(t, filepath.Join("..", "package", "crds", file+".yaml"), &crd)
	for _, v := range crd.Spec.Versions {
		if v.Name == version && v.Served && v.Schema != nil {
			return v.Schema.OpenAPIV3Schema
		}
	}
	t.Fatalf("no served %s schema in %s", version, file)
	return nil
}

func readYAML(t *testing.T, path string, value any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err = yaml.ToJSON(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, value); err != nil {
		t.Fatal(err)
	}
}

func structuralSchema(t *testing.T, props *apiextensionsv1.JSONSchemaProps) *schema.Structural {
	t.Helper()
	var internal apiextensions.JSONSchemaProps
	if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(props, &internal, nil); err != nil {
		t.Fatal(err)
	}
	s, err := schema.NewStructural(&internal)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestClusterProviderConfigExampleSurvivesSchemaPruning(t *testing.T) {
	props := servedSchema(t, "busbar.m.crossplane.io_clusterproviderconfigs", "v1beta1")
	allowed := props.Properties["spec"].Properties["allowedNamespaces"]
	if allowed.Type != "array" || allowed.Items == nil || allowed.Items.Schema == nil || allowed.Items.Schema.Type != "string" {
		t.Fatal("allowedNamespaces must be an array of strings in the packaged CRD")
	}
	var example map[string]any
	readYAML(t, filepath.Join("..", "examples", "namespaced", "providerconfig", "clusterproviderconfig.yaml"), &example)
	pruning.Prune(example, structuralSchema(t, props), true)
	if got := example["spec"].(map[string]any)["allowedNamespaces"]; !reflect.DeepEqual(got, []any{"default"}) {
		t.Fatalf("pruned allowlist = %#v", got)
	}
}

func TestClusterProviderConfigUpgradeDocumentation(t *testing.T) {
	readme, err := os.ReadFile(filepath.Join("..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{
		"spec.allowedNamespaces",
		"defaults to denying all",
		"During upgrade, populate it on existing ClusterProviderConfigs",
		"(examples/namespaced/providerconfig/clusterproviderconfig.yaml)",
	} {
		if !strings.Contains(string(readme), text) {
			t.Errorf("README is missing %q", text)
		}
	}
}

func TestNamespacedProviderConfigCredentialEnum(t *testing.T) {
	tenant := servedSchema(t, "busbar.m.crossplane.io_providerconfigs", "v1beta1")
	shared := servedSchema(t, "busbar.m.crossplane.io_clusterproviderconfigs", "v1beta1")
	if values := credentialSources(t, tenant); !slices.Equal(values, []string{"Secret"}) {
		t.Fatalf("namespaced credential sources = %v", values)
	}
	if values := credentialSources(t, shared); !slices.Contains(values, "None") || !slices.Contains(values, "Filesystem") {
		t.Fatalf("cluster credential sources = %v", values)
	}
}

func credentialSources(t *testing.T, props *apiextensionsv1.JSONSchemaProps) []string {
	t.Helper()
	source := props.Properties["spec"].Properties["credentials"].Properties["source"]
	values := make([]string, 0, len(source.Enum))
	for _, encoded := range source.Enum {
		var value string
		if err := json.Unmarshal(encoded.Raw, &value); err != nil {
			t.Fatal(err)
		}
		values = append(values, value)
	}
	return values
}

func TestPackagedVirtualKeyAdmission(t *testing.T) {
	for _, tc := range []struct {
		group string
		scope string
	}{
		{"busbar.busbar.crossplane.io", testScopeCluster},
		{"busbar.busbar.m.crossplane.io", testScopeNamespaced},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			props := servedSchema(t, tc.group+"_virtualkeys", "v1alpha1")
			structural := structuralSchema(t, props)
			spec := props.Properties["spec"]
			requireValidationRule(t, spec.XValidations, "requires writeConnectionSecretToRef", "writeConnectionSecretToRef")
			requireValidationRule(t, spec.XValidations, "Initial immutable fields", "oldSelf.initProvider")
			for _, branch := range []string{"forProvider", "initProvider"} {
				rules := spec.Properties[branch].XValidations
				for _, fieldName := range []string{"allowedPools", "issueAwsCredential", "name"} {
					requireValidationRule(t, rules, fieldName+" is immutable", "self."+fieldName+" == oldSelf."+fieldName)
				}
			}

			var generated map[string]any
			readYAML(t, filepath.Join("..", "examples-generated", tc.scope, "busbar", "v1alpha1", "virtualkey.yaml"), &generated)
			pruning.Prune(generated, structural, true)
			genSpec, ok := generated["spec"].(map[string]any)
			if !ok {
				t.Fatalf("generated example missing spec")
			}
			ref, ok := genSpec["writeConnectionSecretToRef"].(map[string]any)
			if !ok || ref["name"] == "" || ref["name"] == nil {
				t.Fatalf("generated example missing writeConnectionSecretToRef.name: %#v", ref)
			}
			if tc.scope == testScopeCluster && (ref["namespace"] == "" || ref["namespace"] == nil) {
				t.Fatalf("cluster generated example missing writeConnectionSecretToRef.namespace: %#v", ref)
			}
		})
	}
}

func TestPackagedHookGrantAdmission(t *testing.T) {
	for _, group := range []string{"busbar.busbar.crossplane.io", "busbar.busbar.m.crossplane.io"} {
		t.Run(group, func(t *testing.T) {
			props := servedSchema(t, group+"_hooks", "v1alpha1")
			_ = structuralSchema(t, props)
			spec := props.Properties["spec"]
			requireValidationRule(t, spec.XValidations, "Initial immutable fields", "oldSelf.initProvider")
			for _, branch := range []string{"forProvider", "initProvider"} {
				rules := spec.Properties[branch].XValidations
				for _, fieldName := range []string{"kind", "prompt", "user"} {
					requireValidationRule(t, rules, fieldName+" is immutable", "self."+fieldName+" == oldSelf."+fieldName)
				}
			}
		})
	}
}

func requireValidationRule(t *testing.T, rules apiextensionsv1.ValidationRules, messageSubstr, ruleSubstr string) {
	t.Helper()
	for _, r := range rules {
		if strings.Contains(r.Message, messageSubstr) && strings.Contains(r.Rule, ruleSubstr) {
			return
		}
	}
	t.Fatalf("missing x-kubernetes-validations rule with message %q and expression %q in %#v", messageSubstr, ruleSubstr, rules)
}

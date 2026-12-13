package config

import (
	"context"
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
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apimachinery/pkg/util/yaml"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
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
			admit := admissionValidator(t, tc.group+"_virtualkeys")
			ref := map[string]any{"name": "connection"}
			if tc.scope == testScopeCluster {
				ref["namespace"] = "crossplane-system"
			}
			key := func(pools []any, actions []any, secret map[string]any) map[string]any {
				fields := map[string]any{"name": "checkout"}
				if pools != nil {
					fields["allowedPools"] = pools
				}
				spec := map[string]any{"forProvider": fields, "managementPolicies": actions}
				if secret != nil {
					spec["writeConnectionSecretToRef"] = secret
				}
				return map[string]any{"spec": spec}
			}
			all := []any{"*"}
			if got := admit(key(nil, all, nil), nil); !strings.Contains(got, "requires writeConnectionSecretToRef") {
				t.Errorf("mint with no Secret: %s", got)
			}
			if got := admit(key(nil, []any{"Observe"}, nil), nil); got != "" {
				t.Errorf("observe-only key rejected: %s", got)
			}
			if got := admit(key(nil, all, ref), nil); got != "" {
				t.Errorf("key with Secret rejected: %s", got)
			}
			for _, old := range [][]any{nil, {"default"}} {
				if got := admit(key([]any{}, all, ref), key(old, all, ref)); !strings.Contains(got, "allowedPools is immutable") {
					t.Errorf("pool change from %v to empty: %s", old, got)
				}
			}
			var generated map[string]any
			readYAML(t, filepath.Join("..", "examples-generated", tc.scope, "busbar", "v1alpha1", "virtualkey.yaml"), &generated)
			spec := generated["spec"].(map[string]any)
			spec["managementPolicies"] = all
			if got := admit(generated, nil); got != "" {
				t.Errorf("generated example rejected: %s", got)
			}
		})
	}
}

func TestPackagedHookGrantAdmission(t *testing.T) {
	for _, group := range []string{"busbar.busbar.crossplane.io", "busbar.busbar.m.crossplane.io"} {
		t.Run(group, func(t *testing.T) {
			admit := admissionValidator(t, group+"_hooks")
			hook := func(kind, prompt, user string) map[string]any {
				return map[string]any{"spec": map[string]any{
					"managementPolicies": []any{"*"},
					"forProvider":        map[string]any{"kind": kind, "prompt": prompt, "user": user, "module": "redactor"},
				}}
			}
			old := hook("gate", "ro", "no")
			for field, next := range map[string]map[string]any{
				"kind":   hook("tap", "ro", "no"),
				"prompt": hook("gate", "rw", "no"),
				"user":   hook("gate", "ro", "ro"),
			} {
				if got := admit(next, old); !strings.Contains(got, field+" is immutable") {
					t.Errorf("%s update: %s", field, got)
				}
			}
		})
	}
}

func admissionValidator(t *testing.T, file string) func(map[string]any, map[string]any) string {
	t.Helper()
	s := structuralSchema(t, servedSchema(t, file, "v1alpha1"))
	validator := cel.NewValidator(s, true, celconfig.PerCallLimit)
	return func(current, previous map[string]any) string {
		var old any
		if previous != nil {
			old = previous
		}
		errs, _ := validator.Validate(context.Background(), field.NewPath("resource"), s, current, old, celconfig.RuntimeCELCostBudget)
		if len(errs) == 0 {
			return ""
		}
		return errs.ToAggregate().Error()
	}
}

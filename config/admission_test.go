package config

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	schemacel "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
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
		{testClusterGroup, testScopeCluster},
		{testNamespacedGroup, testScopeNamespaced},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			props := servedSchema(t, tc.group+"_virtualkeys", "v1alpha1")
			structural := structuralSchema(t, props)
			var generated map[string]any
			readYAML(t, filepath.Join("..", "examples-generated", tc.scope, "busbar", "v1alpha1", "virtualkey.yaml"), &generated)
			pruning.Prune(generated, structural, true)
			genSpec, ok := generated["spec"].(map[string]any)
			if !ok {
				t.Fatalf("generated example missing spec")
			}
			ref, ok := genSpec["writeConnectionSecretToRef"].(map[string]any)
			if !ok || ref[testFieldName] == "" || ref[testFieldName] == nil {
				t.Fatalf("generated example missing writeConnectionSecretToRef.name: %#v", ref)
			}
			if tc.scope == testScopeCluster && (ref["namespace"] == "" || ref["namespace"] == nil) {
				t.Fatalf("cluster generated example missing writeConnectionSecretToRef.namespace: %#v", ref)
			}
		})
	}
}

func TestPackagedLifecycleAdmission(t *testing.T) {
	const refField = "writeConnectionSecretToRef"
	const secretRequired = "VirtualKey creation requires writeConnectionSecretToRef"
	const initialImmutable = "Initial immutable fields cannot be added or removed"

	for _, group := range []string{testClusterGroup, testNamespacedGroup} {
		for _, tc := range []struct {
			name      string
			resource  string
			original  map[string]any
			immutable map[string]any
			mutable   map[string]any
		}{
			{
				name:      testVirtualKeys,
				resource:  testVirtualKeys,
				original:  map[string]any{testFieldName: "checkout", "allowedPools": []any{"primary"}, "expiresIn": "90d", "issue": testIssueSigV4, "labels": map[string]any{"team": "core"}},
				immutable: map[string]any{testFieldName: "renamed", "allowedPools": []any{"backup"}, "expiresIn": "30d", "issue": testIssueOther, "labels": map[string]any{"team": "edge"}},
				mutable:   map[string]any{"group": "engineering", "enabled": false},
			},
			{
				name:      "virtualkeys-expiresAt",
				resource:  testVirtualKeys,
				original:  map[string]any{testFieldName: "checkout-expiring", "allowedPools": []any{"primary"}, "expiresAt": float64(1800000000)},
				immutable: map[string]any{"expiresAt": float64(1900000000)},
				mutable:   map[string]any{"group": "engineering", "enabled": false},
			},
			{
				name:      "hooks",
				resource:  "hooks",
				original:  map[string]any{testFieldName: "ranker", "module": "plugin", "kind": "gate", "prompt": "ro", "user": "ro"},
				immutable: map[string]any{"kind": "tap", "prompt": "no", "user": "no"},
				mutable:   map[string]any{"priority": float64(10)},
			},
		} {
			t.Run(group+"/"+tc.name, func(t *testing.T) {
				structural := structuralSchema(t, servedSchema(t, group+"_"+tc.resource, "v1alpha1"))
				validator := schemacel.NewValidator(structural, true, 1_000_000)
				if validator == nil {
					t.Fatal("packaged CRD has no CEL validator")
				}
				validate := func(newSpec, oldSpec map[string]any, want string) {
					t.Helper()
					var oldObj any
					if oldSpec != nil {
						oldObj = map[string]any{testFieldSpec: oldSpec}
					}
					errs, _ := validator.Validate(t.Context(), field.NewPath(""), structural, map[string]any{testFieldSpec: newSpec}, oldObj, 1_000_000)
					if want == "" {
						if len(errs) != 0 {
							t.Fatalf("valid object rejected: %v", errs)
						}
						return
					}
					for _, err := range errs {
						if strings.Contains(err.Detail, want) {
							return
						}
					}
					t.Fatalf("want rejection %q, got %v", want, errs)
				}

				spec := map[string]any{"managementPolicies": []any{"*"}, testForProvider: tc.original}
				if tc.resource == testVirtualKeys {
					ref := map[string]any{testFieldName: "connection"}
					cluster := group == testClusterGroup
					if cluster {
						ref["namespace"] = "default"
					}
					validate(spec, nil, secretRequired)
					for _, key := range []string{testFieldName, "namespace"} {
						if key == "namespace" && !cluster {
							continue
						}
						empty := maps.Clone(ref)
						empty[key] = ""
						spec[refField] = empty
						validate(spec, nil, secretRequired)
					}
					spec[refField] = ref
					validate(map[string]any{"managementPolicies": []any{"Observe"}, testForProvider: map[string]any{}}, nil, "")
				}

				validate(spec, nil, "")
				validate(maps.Clone(spec), spec, "")
				updated := maps.Clone(spec)
				mutable := maps.Clone(tc.original)
				maps.Copy(mutable, tc.mutable)
				updated[testForProvider] = mutable
				validate(updated, spec, "")

				for name, value := range tc.immutable {
					for _, branch := range []string{testForProvider, testInitProvider} {
						oldSpec := maps.Clone(spec)
						oldSpec[branch] = tc.original
						newSpec := maps.Clone(oldSpec)
						changed := maps.Clone(tc.original)
						changed[name] = value
						newSpec[branch] = changed
						validate(newSpec, oldSpec, name+" is immutable")
						if branch == testInitProvider {
							delete(changed, name)
							validate(newSpec, oldSpec, name+" is immutable")
							validate(oldSpec, newSpec, name+" is immutable")
						}
					}
					added := maps.Clone(spec)
					added[testInitProvider] = map[string]any{name: tc.original[name]}
					want := initialImmutable
					if name == "issue" {
						want = "issue is immutable"
					}
					validate(added, spec, want)
					validate(spec, added, want)
				}
			})
		}
	}
}

func TestPackagedVirtualKeySigV4Migration(t *testing.T) {
	publicID := func(id string) map[string]any {
		return map[string]any{"atProvider": map[string]any{"issuedPublicId": id}}
	}
	for _, group := range []string{testClusterGroup, testNamespacedGroup} {
		t.Run(group, func(t *testing.T) {
			structural := structuralSchema(t, servedSchema(t, group+"_virtualkeys", "v1alpha1"))
			validator := schemacel.NewValidator(structural, true, 1_000_000)
			for _, branch := range []string{testForProvider, testInitProvider} {
				t.Run(branch, func(t *testing.T) {
					object := func(issue string, status map[string]any) map[string]any {
						ref := map[string]any{testFieldName: "connection"}
						if group == testClusterGroup {
							ref["namespace"] = "default"
						}
						spec := map[string]any{
							"managementPolicies":         []any{"*"},
							testForProvider:              map[string]any{testFieldName: "checkout"},
							"writeConnectionSecretToRef": ref,
						}
						if issue != "" {
							if branch == testInitProvider {
								spec[branch] = map[string]any{}
							}
							spec[branch].(map[string]any)["issue"] = issue
						}
						obj := map[string]any{"spec": spec}
						if status != nil {
							obj["status"] = status
						}
						return obj
					}
					issued := publicID("AKIAEXAMPLE")
					for _, tc := range []struct {
						name, before, after string
						oldStatus           map[string]any
						allow               bool
					}{
						{"legacy migration", "", testIssueSigV4, issued, true},
						{"unchanged after migration", testIssueSigV4, testIssueSigV4, issued, true},
						{"migration cannot change issue", testIssueSigV4, testIssueOther, issued, false},
						{"migration cannot remove issue", testIssueSigV4, "", issued, false},
						{"missing old status", "", testIssueSigV4, nil, false},
						{"missing old atProvider", "", testIssueSigV4, map[string]any{}, false},
						{"missing old public ID", "", testIssueSigV4, map[string]any{"atProvider": map[string]any{}}, false},
						{"empty old public ID", "", testIssueSigV4, publicID(""), false},
						{"legacy migration cannot select another kind", "", testIssueOther, issued, false},
						{"another kind cannot migrate", testIssueOther, testIssueSigV4, issued, false},
					} {
						t.Run(tc.name, func(t *testing.T) {
							// A public ID in the new object must never authorize the transition.
							errs, _ := validator.Validate(t.Context(), field.NewPath(""), structural,
								object(tc.after, issued), object(tc.before, tc.oldStatus), 1_000_000)
							if tc.allow && len(errs) == 0 {
								return
							}
							if !tc.allow && len(errs) >= 1 {
								allMatch := true
								for _, err := range errs {
									if !strings.Contains(err.Detail, "issue is immutable") {
										allMatch = false
										break
									}
								}
								if allMatch {
									return
								}
							}
							t.Fatalf("admit = %t, CEL errors = %v", tc.allow, errs)
						})
					}
				})
			}
		})
	}
}

func TestProviderConfigAdmissionRejectsInjectedIdentity(t *testing.T) {
	for _, name := range []string{
		"busbar.crossplane.io_providerconfigs",
		"busbar.m.crossplane.io_providerconfigs",
		"busbar.m.crossplane.io_clusterproviderconfigs",
	} {
		t.Run(name, func(t *testing.T) {
			props := servedSchema(t, name, "v1beta1")
			source := props.Properties["spec"].Properties["credentials"].Properties["source"]
			validator := admissionValidator(t, &source)
			if errs := validation.ValidateCustomResource(field.NewPath("source"), "InjectedIdentity", validator); len(errs) == 0 {
				t.Fatal("credentials.source accepted InjectedIdentity")
			}
			if errs := validation.ValidateCustomResource(field.NewPath("source"), "Secret", validator); len(errs) != 0 {
				t.Fatalf("credentials.source rejected Secret: %v", errs)
			}
		})
	}
}

const providerConfigRefField = "providerConfigRef"

func TestNamespacedResourceAdmissionRestrictsProviderConfigKind(t *testing.T) {
	for _, name := range []string{"configs", "hooks", testVirtualKeys} {
		t.Run(name, func(t *testing.T) {
			props := servedSchema(t, testNamespacedGroup+"_"+name, "v1alpha1")
			ref := props.Properties["spec"].Properties[providerConfigRefField]
			validator := admissionValidator(t, &ref)
			for _, kind := range []string{"ProviderConfig", "ClusterProviderConfig", "ProviderConfgi"} {
				errs := validation.ValidateCustomResource(field.NewPath(providerConfigRefField), map[string]any{"kind": kind, testFieldName: "default"}, validator)
				if (len(errs) == 0) != (kind != "ProviderConfgi") {
					t.Errorf("providerConfigRef.kind %q produced validation errors %v", kind, errs)
				}
			}
		})
	}
}

func admissionValidator(t *testing.T, props *apiextensionsv1.JSONSchemaProps) validation.SchemaValidator {
	t.Helper()
	var internal apiextensions.JSONSchemaProps
	if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(props, &internal, nil); err != nil {
		t.Fatal(err)
	}
	validator, _, err := validation.NewSchemaValidator(&internal)
	if err != nil {
		t.Fatal(err)
	}
	return validator
}

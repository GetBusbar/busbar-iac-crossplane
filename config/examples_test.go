package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func TestExamplesMatchProviderContract(t *testing.T) {
	for _, scope := range []string{testScopeCluster, testScopeNamespaced} {
		for _, name := range []string{testConfig, testHook, "virtualkey"} {
			t.Run(scope+"/"+name, func(t *testing.T) {
				data, err := os.ReadFile(filepath.Join("..", "examples", scope, "busbar", name+".yaml"))
				if err != nil {
					t.Fatal(err)
				}
				type example struct {
					APIVersion string `json:"apiVersion"`
					Kind       string `json:"kind"`
					Metadata   struct {
						Name      string `json:"name"`
						Namespace string `json:"namespace"`
					} `json:"metadata"`
					StringData map[string]string `json:"stringData"`
					Spec       struct {
						ForProvider                map[string]any `json:"forProvider"`
						WriteConnectionSecretToRef map[string]any `json:"writeConnectionSecretToRef"`
						ProviderConfigRef          struct {
							Kind string `json:"kind"`
						} `json:"providerConfigRef"`
					} `json:"spec"`
				}
				var object example
				secrets := map[string]example{}
				decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
				for {
					var item example
					if err := decoder.Decode(&item); errors.Is(err, io.EOF) {
						break
					} else if err != nil {
						t.Fatal(err)
					}
					if item.Kind == "Secret" {
						secrets[item.Metadata.Namespace+"/"+item.Metadata.Name] = item
					} else {
						object = item
					}
				}
				group := testClusterGroup
				if scope == testScopeNamespaced {
					group = testNamespacedGroup
				}
				plural := map[string]string{testConfig: "configs", testHook: "hooks", "virtualkey": testVirtualKeys}[name]
				crdData, err := os.ReadFile(filepath.Join("..", "package", "crds", group+"_"+plural+".yaml"))
				if err != nil {
					t.Fatal(err)
				}
				crdJSON, err := yaml.ToJSON(crdData)
				if err != nil {
					t.Fatal(err)
				}
				var crd apiextensions.CustomResourceDefinition
				if err := json.Unmarshal(crdJSON, &crd); err != nil {
					t.Fatal(err)
				}
				if object.Kind != crd.Spec.Names.Kind || object.APIVersion != crd.Spec.Group+"/"+crd.Spec.Versions[0].Name {
					t.Fatalf("example is %s %s; want %s/%s %s", object.APIVersion, object.Kind, crd.Spec.Group, crd.Spec.Versions[0].Name, crd.Spec.Names.Kind)
				}
				properties := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["forProvider"].Properties
				attributes := terraformAttributes(t, "busbar_"+map[string]string{testConfig: testConfig, testHook: testHook, "virtualkey": "virtual_key"}[name])
				for key := range object.Spec.ForProvider {
					if _, ok := properties[key]; !ok {
						t.Fatalf("example field %q is absent from generated CRD", key)
					}
					// A Secret reference stands in for its sensitive attribute.
					attribute, ok := attributes[snakeCase(strings.TrimSuffix(key, "SecretRef"))]
					if !ok {
						t.Fatalf("example field %q maps to no Terraform attribute", key)
					}
					if attribute.Deprecated {
						t.Fatalf("example field %q is deprecated by the Terraform provider", key)
					}
				}

				if scope == testScopeNamespaced && object.Spec.ProviderConfigRef.Kind != "ClusterProviderConfig" {
					t.Fatal("namespaced example needs explicit provider config kind")
				}
				fields := object.Spec.ForProvider
				switch name {
				case testConfig:
					ref, ok := fields["documentSecretRef"].(map[string]any)
					if !ok {
						t.Fatal("missing config documentSecretRef")
					}
					for key := range ref {
						if _, ok := properties["documentSecretRef"].Properties[key]; !ok {
							t.Fatalf("selector field %q absent from generated CRD", key)
						}
					}
					namespace := object.Metadata.Namespace
					if scope == testScopeCluster {
						namespace, ok = ref["namespace"].(string)
						if !ok || namespace == "" {
							t.Fatal("cluster selector needs namespace")
						}
					} else if _, ok := ref["namespace"]; ok {
						t.Fatal("namespaced selector must be local")
					}
					secretName, ok := ref[testFieldName].(string)
					if !ok || secretName == "" {
						t.Fatal("selector needs name")
					}
					key, ok := ref["key"].(string)
					if !ok || key == "" {
						t.Fatal("selector needs key")
					}
					secret, ok := secrets[namespace+"/"+secretName]
					if !ok {
						t.Fatal("matching Secret fixture missing")
					}
					document, ok := secret.StringData[key]
					if !ok {
						t.Fatal("Secret fixture document missing")
					}

					var body map[string]any
					if err := json.Unmarshal([]byte(document), &body); err != nil {
						t.Fatal(err)
					}
					if _, ok := body[testConfig].(map[string]any); !ok {
						t.Fatal("missing config write model")
					}
				case "virtualkey":
					// The bearer token is returned only at creation, as a connection detail.
					ref := object.Spec.WriteConnectionSecretToRef
					if ref[testFieldName] == nil || ref[testFieldName] == "" {
						t.Fatal("virtual key example must write its one-time token to a connection secret")
					}
					if _, ok := ref["namespace"]; ok != (scope == testScopeCluster) {
						t.Fatal("only cluster-scoped connection secret references carry a namespace")
					}
				case testHook:
					if fields["kind"] != "gate" || fields["module"] != "pii-redactor" || fields["prompt"] != "rw" || !reflect.DeepEqual(fields["phase"], []any{"request"}) {
						t.Fatal("invalid redactor hook contract")
					}
					for _, retired := range []string{"at", "webhook"} {
						if _, ok := fields[retired]; ok {
							t.Fatalf("retired hook field %q", retired)
						}
					}
					if _, ok := fields[testFieldName]; ok {
						t.Fatal("hook name belongs in external-name annotation or metadata.name")
					}
				}
			})
		}
	}
}

func TestInstallExample(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "examples", "install.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	type installObject struct {
		Kind     string `json:"kind"`
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Spec struct {
			Package          string `json:"package"`
			RuntimeConfigRef struct {
				Kind string `json:"kind"`
				Name string `json:"name"`
			} `json:"runtimeConfigRef"`
			DeploymentTemplate struct {
				Spec struct {
					Template struct {
						Spec struct {
							TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds"`
						} `json:"spec"`
					} `json:"template"`
				} `json:"spec"`
			} `json:"deploymentTemplate"`
		} `json:"spec"`
	}
	objects := map[string]installObject{}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		var item installObject
		if err := decoder.Decode(&item); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		objects[item.Kind] = item
	}
	provider := objects["Provider"]
	if provider.Spec.Package != "ghcr.io/getbusbar/provider-busbar:v0.2.0" {
		t.Fatal("install example must use the published busbar package")
	}
	// The pod must outlive the manager's 90s graceful shutdown, or SIGKILL can
	// interrupt VirtualKey Secret publication or unpublished-key revocation.
	runtimeConfig, ok := objects[provider.Spec.RuntimeConfigRef.Kind]
	if provider.Spec.RuntimeConfigRef.Kind != "DeploymentRuntimeConfig" || !ok || runtimeConfig.Metadata.Name != provider.Spec.RuntimeConfigRef.Name {
		t.Fatal("install example must reference its bundled DeploymentRuntimeConfig")
	}
	if grace := runtimeConfig.Spec.DeploymentTemplate.Spec.Template.Spec.TerminationGracePeriodSeconds; grace == nil || *grace < 90 {
		t.Fatal("install example must set terminationGracePeriodSeconds to at least 90")
	}
}

func TestConfigSecretReferenceAdmissionRule(t *testing.T) {
	const requiredRule = "!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.documentSecretRef) || (has(self.initProvider) && has(self.initProvider.documentSecretRef))"
	for _, group := range []string{testClusterGroup, testNamespacedGroup} {
		t.Run(group, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "package", "crds", group+"_configs.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			data, err = yaml.ToJSON(data)
			if err != nil {
				t.Fatal(err)
			}
			var crd apiextensions.CustomResourceDefinition
			if err := json.Unmarshal(data, &crd); err != nil {
				t.Fatal(err)
			}
			spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
			found := false
			for _, rule := range spec.XValidations {
				if rule.Rule == requiredRule {
					found = true
				}
			}
			if !found {
				t.Fatal("Config admission must accept either forProvider or initProvider documentSecretRef")
			}
			for _, key := range spec.Properties["forProvider"].Required {
				if key == "documentSecretRef" {
					t.Fatal("init-only SecretRef cannot be unconditionally required in forProvider")
				}
			}
			if _, ok := spec.Properties["initProvider"].Properties["documentSecretRef"]; !ok {
				t.Fatal("initProvider SecretRef schema missing")
			}
		})
	}
}

type terraformAttribute struct {
	Deprecated bool `json:"deprecated"`
}

// terraformAttributes returns the attributes of a resource in the embedded
// Terraform provider schema.
func terraformAttributes(t *testing.T, resource string) map[string]terraformAttribute {
	t.Helper()
	var schema struct {
		ProviderSchemas map[string]struct {
			ResourceSchemas map[string]struct {
				Block struct {
					Attributes map[string]terraformAttribute `json:"attributes"`
				} `json:"block"`
			} `json:"resource_schemas"`
		} `json:"provider_schemas"`
	}
	if err := json.Unmarshal(providerSchema, &schema); err != nil {
		t.Fatal(err)
	}
	for _, provider := range schema.ProviderSchemas {
		if r, ok := provider.ResourceSchemas[resource]; ok {
			return r.Block.Attributes
		}
	}
	t.Fatalf("resource %s missing from provider schema", resource)
	return nil
}

func snakeCase(field string) string {
	var b strings.Builder
	for _, r := range field {
		if unicode.IsUpper(r) {
			b.WriteByte('_')
			r = unicode.ToLower(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}

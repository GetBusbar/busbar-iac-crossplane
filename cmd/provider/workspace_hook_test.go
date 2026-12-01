package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/feature"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/upjet/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"

	cluster "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/busbar/v1alpha1"
	namespaced "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/busbar/v1alpha1"
	"github.com/GetBusbar/busbar-iac-crossplane/config"
)

// An explicit empty phase list selects all stages and must override a narrower
// initProvider list when the runtime produces Terraform configuration.
func TestWorkspaceHookEmptyPhase(t *testing.T) {
	for _, scope := range []string{testScopeCluster, testScopeNamespaced} {
		for _, tc := range []struct {
			name, forFields, initFields string
			initOnly                    bool
		}{
			{"emptyOverridesInit", `,"phase":[]`, `"phase":["request"]`, false},
			{"emptyInitOnly", "", `"phase":[]`, true},
		} {
			t.Run(scope+"/"+tc.name, func(t *testing.T) {
				var managed resource.Terraformed = &cluster.Hook{}
				provider := config.GetProvider()
				if scope == testScopeNamespaced {
					managed = &namespaced.Hook{}
					provider = config.GetProviderNamespaced()
				}
				fixture := fmt.Sprintf(`{"metadata":{"name":"hook","namespace":"default"},"spec":{"forProvider":{"kind":"gate","module":"installed-plugin"%s},"initProvider":{%s}}}`, tc.forFields, tc.initFields)
				if err := json.Unmarshal([]byte(fixture), managed); err != nil {
					t.Fatal(err)
				}
				t.Run("typedJSON", func(t *testing.T) {
					wire, err := json.Marshal(managed)
					if err != nil {
						t.Fatal(err)
					}
					var output struct {
						Spec struct {
							ForProvider struct {
								Phase json.RawMessage `json:"phase"`
							} `json:"forProvider"`
							InitProvider struct {
								Phase json.RawMessage `json:"phase"`
							} `json:"initProvider"`
						} `json:"spec"`
					}
					if err := json.Unmarshal(wire, &output); err != nil {
						t.Fatal(err)
					}
					if tc.initOnly {
						if len(output.Spec.ForProvider.Phase) != 0 || string(output.Spec.InitProvider.Phase) != "[]" {
							t.Fatalf("init-only phase lost distinction: %s", wire)
						}
					} else if string(output.Spec.ForProvider.Phase) != "[]" {
						t.Fatalf("explicit empty forProvider phase lost: %s", wire)
					}
				})
				flags := &feature.Flags{}
				flags.Enable(feature.EnableBetaManagementPolicies)
				dir := t.TempDir()
				setup := terraform.Setup{Version: testTerraformVersion, Requirement: terraform.ProviderRequirement{Source: "getbusbar/busbar", Version: testVersion}, Configuration: map[string]any{}}
				producer, err := terraform.NewFileProducer(context.Background(), newConfigSecretReader(t, ""), dir, managed, setup, provider.Resources["busbar_hook"], terraform.WithFileProducerFeatures(flags))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := producer.WriteMainTF(); err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(filepath.Join(dir, "main.tf.json"))
				if err != nil {
					t.Fatal(err)
				}
				var output struct {
					Resource map[string]map[string]struct {
						Phase     json.RawMessage `json:"phase"`
						Lifecycle struct {
							IgnoreChanges []string `json:"ignore_changes"`
						} `json:"lifecycle"`
					} `json:"resource"`
				}
				if err := json.Unmarshal(data, &output); err != nil {
					t.Fatal(err)
				}
				got := output.Resource["busbar_hook"]["hook"]
				if string(got.Phase) != "[]" {
					t.Errorf("phase = %s; want [] (all stages)", got.Phase)
				}
				ignored := got.Lifecycle.IgnoreChanges
				if tc.initOnly {
					if len(ignored) != 1 || ignored[0] != "phase" {
						t.Errorf("ignore_changes = %v; want [phase]", ignored)
					}
				} else if len(ignored) != 0 {
					t.Errorf("ignore_changes = %v; want none for explicit forProvider phase", ignored)
				}
			})
		}
	}
}

// Hook settings are a Secret reference like the Config document, so an
// init-only reference must likewise be ignored after creation.
func TestWorkspaceHookSettingsSecretReferences(t *testing.T) {
	settings := `{"threshold":1}`
	kind, module := "gate", "pii-redactor"
	for _, scope := range []string{testScopeCluster, testScopeNamespaced} {
		for _, mode := range []string{testForProvider, testInitOnly} {
			t.Run(scope+"/"+mode, func(t *testing.T) {
				clusterRef := xpv1.SecretKeySelector{SecretReference: xpv1.SecretReference{Name: "gateway-config-document", Namespace: testDefault}, Key: testDocumentKey}
				localRef := xpv1.LocalSecretKeySelector{LocalSecretReference: xpv1.LocalSecretReference{Name: "gateway-config-document"}, Key: testDocumentKey}
				var managed resource.Terraformed
				provider := config.GetProvider()
				if scope == testScopeCluster {
					object := &cluster.Hook{Spec: cluster.HookSpec{ForProvider: cluster.HookParameters{Kind: &kind, Module: &module}}}
					if mode == testInitOnly {
						object.Spec.InitProvider.SettingsSecretRef = &clusterRef
					} else {
						object.Spec.ForProvider.SettingsSecretRef = &clusterRef
					}
					managed = object
				} else {
					object := &namespaced.Hook{ObjectMeta: metav1.ObjectMeta{Namespace: testDefault}, Spec: namespaced.HookSpec{ForProvider: namespaced.HookParameters{Kind: &kind, Module: &module}}}
					if mode == testInitOnly {
						object.Spec.InitProvider.SettingsSecretRef = &localRef
					} else {
						object.Spec.ForProvider.SettingsSecretRef = &localRef
					}
					managed = object
					provider = config.GetProviderNamespaced()
				}
				var ignored []string
				if mode == testInitOnly {
					ignored = []string{"settings"}
				}
				flags := &feature.Flags{}
				flags.Enable(feature.EnableBetaManagementPolicies)
				store := newWorkspaceStore(logging.NewNopLogger(), flags)
				terraform.WithDisableInit(true)(store)
				managed.SetName("hook")
				managed.SetUID(uuid.NewUUID())
				t.Cleanup(func() {
					if err := store.Remove(managed); err != nil {
						t.Error(err)
					}
				})
				reader := newConfigSecretReader(t, settings)
				setup := terraform.Setup{Version: testTerraformVersion, Requirement: terraform.ProviderRequirement{Source: "getbusbar/busbar", Version: testVersion}, Configuration: map[string]any{}}
				if _, err := store.Workspace(context.Background(), reader, managed, setup, provider.Resources["busbar_hook"]); err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(filepath.Join(os.TempDir(), string(managed.GetUID()), "main.tf.json"))
				if err != nil {
					t.Fatal(err)
				}
				var output struct {
					Resource map[string]map[string]struct {
						Settings  string `json:"settings"`
						Lifecycle struct {
							IgnoreChanges []string `json:"ignore_changes"`
						} `json:"lifecycle"`
					} `json:"resource"`
				}
				if err := json.Unmarshal(data, &output); err != nil {
					t.Fatal(err)
				}
				got := output.Resource["busbar_hook"]["hook"]
				if got.Settings != settings || !reflect.DeepEqual(got.Lifecycle.IgnoreChanges, ignored) {
					t.Fatalf("workspace hook=%#v; want settings=%s ignored=%v", got, settings, ignored)
				}
			})
		}
	}
}

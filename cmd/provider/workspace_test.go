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
	ujconfig "github.com/crossplane/upjet/v2/pkg/config"
	"github.com/crossplane/upjet/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cluster "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/busbar/v1alpha1"
	namespaced "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/busbar/v1alpha1"
	"github.com/GetBusbar/busbar-iac-crossplane/config"
)

func TestWorkspaceManagementPolicies(t *testing.T) {
	priority := float64(42)
	kind, module := "gate", "my-installed-ranker"
	for _, tc := range []struct {
		name     string
		managed  resource.Terraformed
		provider *ujconfig.Provider
	}{
		{testScopeCluster, &cluster.Hook{Spec: cluster.HookSpec{ForProvider: cluster.HookParameters{Kind: &kind, Module: &module}, InitProvider: cluster.HookInitParameters{Priority: &priority}}}, config.GetProvider()},
		{testScopeNamespaced, &namespaced.Hook{Spec: namespaced.HookSpec{ForProvider: namespaced.HookParameters{Kind: &kind, Module: &module}, InitProvider: namespaced.HookInitParameters{Priority: &priority}}}, config.GetProviderNamespaced()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := &feature.Flags{}
			store := newWorkspaceStore(logging.NewNopLogger(), flags)
			store.DisableCLI()
			flags.Enable(feature.EnableBetaManagementPolicies)
			tc.managed.SetName("hook")
			tc.managed.SetUID(uuid.NewUUID())
			t.Cleanup(func() {
				if err := store.Remove(tc.managed); err != nil {
					t.Error(err)
				}
			})
			setup := terraform.Setup{Version: testTerraformVersion, Requirement: terraform.ProviderRequirement{Source: testProviderSource, Version: testVersion}, Configuration: map[string]any{}}
			if _, err := store.Workspace(context.Background(), newConfigSecretReader(t, ""), tc.managed, setup, tc.provider.Resources["busbar_hook"]); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(os.TempDir(), string(tc.managed.GetUID()), "main.tf.json"))
			if err != nil {
				t.Fatal(err)
			}
			var mainTF struct {
				Resource map[string]map[string]struct {
					Priority  float64 `json:"priority"`
					Lifecycle struct {
						IgnoreChanges []string `json:"ignore_changes"`
					} `json:"lifecycle"`
				} `json:"resource"`
			}
			if err := json.Unmarshal(data, &mainTF); err != nil {
				t.Fatal(err)
			}
			got := mainTF.Resource["busbar_hook"]["hook"]
			if got.Priority != priority || len(got.Lifecycle.IgnoreChanges) != 1 || got.Lifecycle.IgnoreChanges[0] != "priority" {
				t.Fatal("initProvider priority must be used on creation and ignored for later updates")
			}
		})
	}
}

// Config secret references are resolved through the same client contract as the
// controller, backed here by an actual fake Kubernetes Secret store.
type configSecretReader struct {
	client   client.Client
	selected []xpv1.SecretKeySelector
}

func newConfigSecretReader(t *testing.T, document string) *configSecretReader {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: testConfigSecretName, Namespace: testDefault}, Data: map[string][]byte{testDocumentKey: []byte(document), testOverride: []byte(`{"config":{"config_version":1,"providers":{},"pools":{"models":{}}}}`)}}
	return &configSecretReader{client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()}
}
func (r *configSecretReader) GetSecretData(ctx context.Context, ref *xpv1.SecretReference) (map[string][]byte, error) {
	secret := &corev1.Secret{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: ref.Name, Namespace: ref.Namespace}, secret); err != nil {
		return nil, err
	}
	return secret.Data, nil
}
func (r *configSecretReader) GetSecretValue(ctx context.Context, sel xpv1.SecretKeySelector) ([]byte, error) {
	data, err := r.GetSecretData(ctx, &sel.SecretReference)
	if err != nil {
		return nil, err
	}
	value, ok := data[sel.Key]
	if !ok {
		return nil, fmt.Errorf("missing secret key %q", sel.Key)
	}
	r.selected = append(r.selected, sel)
	return value, nil
}
func TestWorkspaceConfigSecretReferences(t *testing.T) {
	document := `{"config":{"config_version":1,"providers":{},"pools":{}}}`
	override := `{"config":{"config_version":1,"providers":{},"pools":{"models":{}}}}`
	for _, scope := range []string{testScopeCluster, testScopeNamespaced} {
		for _, mode := range []string{testForProvider, testInitOnly, testOverride} {
			t.Run(scope+"/"+mode, func(t *testing.T) {
				clusterRef := xpv1.SecretKeySelector{SecretReference: xpv1.SecretReference{Name: testConfigSecretName, Namespace: testDefault}, Key: testDocumentKey}
				localRef := xpv1.LocalSecretKeySelector{LocalSecretReference: xpv1.LocalSecretReference{Name: testConfigSecretName}, Key: testDocumentKey}
				clusterOverride, localOverride := clusterRef, localRef
				clusterOverride.Key = testOverride
				localOverride.Key = testOverride
				var managed resource.Terraformed
				provider := config.GetProvider()
				want, keys := document, []string{testDocumentKey}
				ignored := []string(nil)
				if scope == testScopeCluster {
					object := &cluster.Config{}
					if mode != testForProvider {
						object.Spec.InitProvider.DocumentSecretRef = &clusterRef
					}
					if mode == testForProvider {
						object.Spec.ForProvider.DocumentSecretRef = &clusterRef
					}
					if mode == testOverride {
						object.Spec.ForProvider.DocumentSecretRef = &clusterOverride
					}
					managed = object
				} else {
					object := &namespaced.Config{ObjectMeta: metav1.ObjectMeta{Namespace: testDefault}}
					if mode != testForProvider {
						object.Spec.InitProvider.DocumentSecretRef = &localRef
					}
					if mode == testForProvider {
						object.Spec.ForProvider.DocumentSecretRef = &localRef
					}
					if mode == testOverride {
						object.Spec.ForProvider.DocumentSecretRef = &localOverride
					}
					managed = object
					provider = config.GetProviderNamespaced()
				}
				if mode == testInitOnly {
					ignored = []string{testDocumentKey}
				}
				if mode == testOverride {
					want = override
					keys = []string{testOverride}
				}
				flags := &feature.Flags{}
				flags.Enable(feature.EnableBetaManagementPolicies)
				store := newWorkspaceStore(logging.NewNopLogger(), flags)
				store.DisableCLI()
				managed.SetName("config")
				managed.SetUID(uuid.NewUUID())
				t.Cleanup(func() {
					if err := store.Remove(managed); err != nil {
						t.Error(err)
					}
				})
				reader := newConfigSecretReader(t, document)
				setup := terraform.Setup{Version: testTerraformVersion, Requirement: terraform.ProviderRequirement{Source: testProviderSource, Version: testVersion}, Configuration: map[string]any{}}
				if _, err := store.Workspace(context.Background(), reader, managed, setup, provider.Resources["busbar_config"]); err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(filepath.Join(os.TempDir(), string(managed.GetUID()), "main.tf.json"))
				if err != nil {
					t.Fatal(err)
				}
				var output struct {
					Resource map[string]map[string]struct {
						Document  string `json:"document"`
						Lifecycle struct {
							IgnoreChanges []string `json:"ignore_changes"`
						} `json:"lifecycle"`
					} `json:"resource"`
				}
				if err := json.Unmarshal(data, &output); err != nil {
					t.Fatal(err)
				}
				got := output.Resource["busbar_config"]["config"]
				if got.Document != want || !reflect.DeepEqual(got.Lifecycle.IgnoreChanges, ignored) {
					t.Fatalf("workspace config=%#v; want document=%s ignored=%v", got, want, ignored)
				}
				if len(reader.selected) != len(keys) {
					t.Fatalf("resolved selectors = %#v; want keys%v", reader.selected, keys)
				}
				for i, key := range keys {
					expected := clusterRef
					expected.Key = key
					if reader.selected[i] != expected {
						t.Fatalf("resolved selector=%#v; want %#v", reader.selected[i], expected)
					}
				}
			})
		}
	}
}

func TestWorkspaceIgnoresSensitiveInitWhenManagementPoliciesAreDisabled(t *testing.T) {
	for _, tc := range []struct {
		tr       resource.Terraformed
		provider *ujconfig.Provider
		field    string
		ref      string
	}{
		{&cluster.Config{}, config.GetProvider(), "document", "documentSecretRef"},
		{&cluster.Hook{}, config.GetProvider(), "settings", "settingsSecretRef"},
		{&namespaced.Config{}, config.GetProviderNamespaced(), "document", "documentSecretRef"},
		{&namespaced.Hook{}, config.GetProviderNamespaced(), "settings", "settingsSecretRef"},
	} {
		t.Run(tc.tr.GetTerraformResourceType()+"/"+fmt.Sprintf("%T", tc.tr), func(t *testing.T) {
			fixture := fmt.Sprintf(`{"metadata":{"name":"fixture","namespace":"default"},"spec":{"initProvider":{%q:{"name":"%s","namespace":"default","key":"%s"}}}}`, tc.ref, testConfigSecretName, testDocumentKey)
			if err := json.Unmarshal([]byte(fixture), tc.tr); err != nil {
				t.Fatal(err)
			}
			tc.tr.SetUID(uuid.NewUUID())
			store := newWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
			store.DisableCLI()
			t.Cleanup(func() { _ = store.Remove(tc.tr) })
			reader := newConfigSecretReader(t, `{"ignored":true}`)
			setup := terraform.Setup{Version: testTerraformVersion, Requirement: terraform.ProviderRequirement{Source: testProviderSource}}
			if _, err := store.Workspace(context.Background(), reader, tc.tr, setup, tc.provider.Resources[tc.tr.GetTerraformResourceType()]); err != nil {
				t.Fatal(err)
			}
			main := readMainTerraform(t, tc.tr)
			if _, found := main.Resource[tc.tr.GetTerraformResourceType()]["fixture"][tc.field]; found || len(reader.selected) != 0 {
				t.Fatalf("disabled initProvider resolved %s: %#v", tc.field, reader.selected)
			}
		})
	}
}

type mainTerraform struct {
	Provider map[string]map[string]any            `json:"provider"`
	Resource map[string]map[string]map[string]any `json:"resource"`
}

func readMainTerraform(t *testing.T, tr resource.Terraformed) mainTerraform {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(os.TempDir(), string(tr.GetUID()), "main.tf.json"))
	if err != nil {
		t.Fatal(err)
	}
	var main mainTerraform
	if err := json.Unmarshal(data, &main); err != nil {
		t.Fatal(err)
	}
	return main
}

func TestWorkspaceEscapesLiteralProviderAndResourceValues(t *testing.T) {
	const token = `${file("a")}`
	const document = `{"value":"${file(\"b\")} %{ if true }"}`
	obj := &cluster.Config{ObjectMeta: metav1.ObjectMeta{Name: "fixture", UID: uuid.NewUUID()}}
	obj.Spec.ForProvider.DocumentSecretRef = &xpv1.SecretKeySelector{
		SecretReference: xpv1.SecretReference{Name: testConfigSecretName, Namespace: testDefault},
		Key:             testDocumentKey,
	}
	store := newWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
	store.DisableCLI()
	t.Cleanup(func() { _ = store.Remove(obj) })
	setup := terraform.Setup{
		Version:       testTerraformVersion,
		Requirement:   terraform.ProviderRequirement{Source: testProviderSource},
		Configuration: terraform.ProviderConfiguration{"token": token, "insecure": false},
	}
	if _, err := store.Workspace(context.Background(), newConfigSecretReader(t, document), obj, setup, config.GetProvider().Resources[obj.GetTerraformResourceType()]); err != nil {
		t.Fatal(err)
	}
	main := readMainTerraform(t, obj)
	if main.Provider["busbar"]["token"] != `$${file("a")}` || main.Provider["busbar"]["insecure"] != false {
		t.Fatalf("provider configuration was not escaped literally: %#v", main.Provider)
	}
	if got := main.Resource[obj.GetTerraformResourceType()]["fixture"]["document"]; got != `{"value":"$${file(\"b\")} %%{ if true }"}` {
		t.Fatalf("workspace document = %#v", got)
	}
	if setup.Configuration["token"] != token {
		t.Fatal("workspace rewrote the original provider configuration")
	}
}

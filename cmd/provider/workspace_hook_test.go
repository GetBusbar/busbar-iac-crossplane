package main

import (
	"context"
	"encoding/json"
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

	cluster "github.com/GetBusbar/provider-busbar/apis/cluster/busbar/v1alpha1"
	namespaced "github.com/GetBusbar/provider-busbar/apis/namespaced/busbar/v1alpha1"
	"github.com/GetBusbar/provider-busbar/config"
)

// Hook settings are a Secret reference like the Config document, so an
// init-only reference must likewise be ignored after creation.
func TestWorkspaceHookSettingsSecretReferences(t *testing.T) {
	settings := `{"threshold":1}`
	kind, module := "gate", "pii-redactor"
	for _, scope := range []string{"cluster", "namespaced"} {
		for _, mode := range []string{"for-provider", "init-only"} {
			t.Run(scope+"/"+mode, func(t *testing.T) {
				clusterRef := xpv1.SecretKeySelector{SecretReference: xpv1.SecretReference{Name: "gateway-config-document", Namespace: "default"}, Key: "document"}
				localRef := xpv1.LocalSecretKeySelector{LocalSecretReference: xpv1.LocalSecretReference{Name: "gateway-config-document"}, Key: "document"}
				var managed resource.Terraformed
				provider := config.GetProvider()
				if scope == "cluster" {
					object := &cluster.Hook{Spec: cluster.HookSpec{ForProvider: cluster.HookParameters{Kind: &kind, Module: &module}}}
					if mode == "init-only" {
						object.Spec.InitProvider.SettingsSecretRef = &clusterRef
					} else {
						object.Spec.ForProvider.SettingsSecretRef = &clusterRef
					}
					managed = object
				} else {
					object := &namespaced.Hook{ObjectMeta: metav1.ObjectMeta{Namespace: "default"}, Spec: namespaced.HookSpec{ForProvider: namespaced.HookParameters{Kind: &kind, Module: &module}}}
					if mode == "init-only" {
						object.Spec.InitProvider.SettingsSecretRef = &localRef
					} else {
						object.Spec.ForProvider.SettingsSecretRef = &localRef
					}
					managed = object
					provider = config.GetProviderNamespaced()
				}
				var ignored []string
				if mode == "init-only" {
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
				setup := terraform.Setup{Version: "1.5.7", Requirement: terraform.ProviderRequirement{Source: "getbusbar/busbar", Version: "0.1.0"}, Configuration: map[string]any{}}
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

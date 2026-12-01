package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/feature"
	ujconfig "github.com/crossplane/upjet/v2/pkg/config"
	"github.com/crossplane/upjet/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/terraform"

	cluster "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/busbar/v1alpha1"
	namespaced "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/busbar/v1alpha1"
	"github.com/GetBusbar/busbar-iac-crossplane/config"
)

// Exercise the runtime's own initProvider merge and final JSON serialization,
// without invoking Terraform or making an API request.
func TestWorkspaceVirtualKeyPools(t *testing.T) {
	for _, scope := range []struct {
		name     string
		factory  func() resource.Terraformed
		provider *ujconfig.Provider
	}{
		{testScopeCluster, func() resource.Terraformed { return &cluster.VirtualKey{} }, config.GetProvider()},
		{testScopeNamespaced, func() resource.Terraformed { return &namespaced.VirtualKey{} }, config.GetProviderNamespaced()},
	} {
		t.Run(scope.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, forProvider, initProvider, want string
				ignored                               bool
			}{
				{"emptyOverridesInit", `{"allowedPools":[]}`, `{"allowedPools":["initial"]}`, `[]`, false},
				{"emptyInitOnly", `{}`, `{"allowedPools":[]}`, `[]`, true},
				{"omitted", `{}`, `{}`, "", false},
				{"empty", `{"allowedPools":[]}`, `{}`, `[]`, false},
				{"nonempty", `{"allowedPools":["desired"]}`, `{}`, `["desired"]`, false},
				{"nonemptyOverridesEmptyInit", `{"allowedPools":["desired"]}`, `{"allowedPools":[]}`, `["desired"]`, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					managed := scope.factory()
					fixture := fmt.Sprintf(`{"metadata":{"name":"key","namespace":"default"},"spec":{"forProvider":%s,"initProvider":%s}}`, tc.forProvider, tc.initProvider)
					if err := json.Unmarshal([]byte(fixture), managed); err != nil {
						t.Fatal(err)
					}
					flags := &feature.Flags{}
					flags.Enable(feature.EnableBetaManagementPolicies)
					dir := t.TempDir()
					setup := terraform.Setup{Version: testTerraformVersion, Requirement: terraform.ProviderRequirement{Source: "getbusbar/busbar", Version: testVersion}, Configuration: map[string]any{}}
					producer, err := terraform.NewFileProducer(context.Background(), newConfigSecretReader(t, ""), dir, managed, setup, scope.provider.Resources["busbar_virtual_key"], terraform.WithFileProducerFeatures(flags))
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
							AllowedPools json.RawMessage `json:"allowed_pools"`
							Lifecycle    struct {
								IgnoreChanges []string `json:"ignore_changes"`
							} `json:"lifecycle"`
						} `json:"resource"`
					}
					if err := json.Unmarshal(data, &output); err != nil {
						t.Fatal(err)
					}
					got, exists := output.Resource["busbar_virtual_key"]["key"]
					if !exists {
						t.Fatal("rendered VirtualKey resource missing")
					}
					// RawMessage keeps omitted, null, and [] distinct.
					if string(got.AllowedPools) != tc.want {
						t.Errorf("allowed_pools = %s; want %q", got.AllowedPools, tc.want)
					}
					ignored := got.Lifecycle.IgnoreChanges
					if tc.ignored {
						if len(ignored) != 1 || ignored[0] != "allowed_pools" {
							t.Errorf("ignore_changes = %v; want [allowed_pools]", ignored)
						}
					} else if len(ignored) != 0 {
						t.Errorf("ignore_changes = %v; want none", ignored)
					}
				})
			}
		})
	}
}

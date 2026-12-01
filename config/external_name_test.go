package config

import (
	"testing"

	ujconfig "github.com/crossplane/upjet/v2/pkg/config"
)

func TestHookExternalName(t *testing.T) {
	e := ExternalNameConfigs["busbar_hook"]
	got, err := e.GetExternalNameFn(map[string]any{testFieldName: testRedactor})
	if err != nil || got != testRedactor {
		t.Fatalf("hook identity = %q, %v", got, err)
	}
	for _, state := range []map[string]any{{}, {testFieldName: nil}, {testFieldName: true}, {testFieldName: ""}} {
		if _, err := e.GetExternalNameFn(state); err == nil {
			t.Fatal("invalid hook identity accepted")
		}
	}
	args := map[string]any{}
	e.SetIdentifierArgumentFn(args, testRedactor)
	if args[testFieldName] != testRedactor {
		t.Fatal("hook name not configured")
	}
}

func TestProvidersApplyExternalNames(t *testing.T) {
	for name, p := range map[string]*ujconfig.Provider{testScopeCluster: GetProvider(), testScopeNamespaced: GetProviderNamespaced()} {
		t.Run(name, func(t *testing.T) {
			hook := p.Resources["busbar_hook"].ExternalName
			if hook.GetExternalNameFn == nil {
				t.Fatal("hook external name not configured")
			}
			if got, err := hook.GetExternalNameFn(map[string]any{testFieldName: testRedactor}); err != nil || got != testRedactor {
				t.Fatalf("hook identity = %q, %v; want the hook name", got, err)
			}
			// Server-assigned identities must not be initialised from metadata.name.
			for _, resource := range []string{"busbar_virtual_key", "busbar_config"} {
				if !p.Resources[resource].ExternalName.DisableNameInitializer {
					t.Fatalf("%s external name is initialised from metadata.name; want the provider-assigned id", resource)
				}
			}
		})
	}
}

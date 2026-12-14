package config

import (
	"encoding/json"
	"fmt"
	"testing"

	cluster "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/busbar/v1alpha1"
	namespaced "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/busbar/v1alpha1"
)

type virtualKeyPools interface {
	GetParameters() (map[string]any, error)
	GetInitParameters() (map[string]any, error)
	GetObservation() (map[string]any, error)
	SetParameters(map[string]any) error
	SetObservation(map[string]any) error
	GetMergedParameters(bool) (map[string]any, error)
	LateInitialize([]byte) (bool, error)
}

func TestVirtualKeySettersReplacePoolLists(t *testing.T) {
	for scope, factory := range virtualKeyPoolFactories {
		key := factory()
		for _, setter := range []struct {
			name string
			set  func(map[string]any) error
			get  func() (map[string]any, error)
		}{
			{"parameters", key.SetParameters, key.GetParameters},
			{"observation", key.SetObservation, key.GetObservation},
		} {
			t.Run(scope+"/"+setter.name, func(t *testing.T) {
				for _, tc := range []struct {
					values map[string]any
					want   string
				}{
					{map[string]any{"allowed_pools": []string{"restricted"}}, `["restricted"]`},
					{map[string]any{}, ""},
					{map[string]any{"allowed_pools": []string{}}, `[]`},
				} {
					if err := setter.set(tc.values); err != nil {
						t.Fatal(err)
					}
					got, err := setter.get()
					if err != nil {
						t.Fatal(err)
					}
					assertPoolValue(t, got, "allowed_pools", tc.want)
				}
			})
		}
	}
}

var virtualKeyPoolFactories = map[string]func() virtualKeyPools{
	testScopeCluster:    func() virtualKeyPools { return &cluster.VirtualKey{} },
	testScopeNamespaced: func() virtualKeyPools { return &namespaced.VirtualKey{} },
}

func decodeVirtualKeyPools(t *testing.T, factory func() virtualKeyPools, fixture string) virtualKeyPools {
	t.Helper()
	key := factory()
	if err := json.Unmarshal([]byte(fixture), key); err != nil {
		t.Fatal(err)
	}
	return key
}

// Preserve the distinction between omitted and explicit empty pool lists on the wire.
// Compare wire values as JSON so nil and an empty collection cannot compare equal.
func assertPoolValue(t *testing.T, values map[string]any, field, want string) {
	t.Helper()
	value, present := values[field]
	if want == "" {
		if present {
			t.Fatalf("%s = %#v; want omitted", field, value)
		}
		return
	}
	if !present {
		t.Fatalf("%s omitted; want %s", field, want)
	}
	got, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("%s = %s; want %s", field, got, want)
	}
}

func TestVirtualKeyPoolsSerialization(t *testing.T) {
	for scope, factory := range virtualKeyPoolFactories {
		t.Run(scope, func(t *testing.T) {
			for _, tc := range []struct{ name, fields, want string }{
				{"omitted", `{}`, ""},
				{"empty", `{"allowedPools":[]}`, `[]`},
				{"nonempty", `{"allowedPools":["restricted"]}`, `["restricted"]`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					fixture := fmt.Sprintf(`{"spec":{"forProvider":%s,"initProvider":%s},"status":{"atProvider":%s}}`, tc.fields, tc.fields, tc.fields)
					key := decodeVirtualKeyPools(t, factory, fixture)
					t.Run("kubernetes", func(t *testing.T) {
						wire, err := json.Marshal(key)
						if err != nil {
							t.Fatal(err)
						}
						var document struct {
							Spec struct {
								ForProvider  map[string]any `json:"forProvider"`
								InitProvider map[string]any `json:"initProvider"`
							} `json:"spec"`
							Status struct {
								AtProvider map[string]any `json:"atProvider"`
							} `json:"status"`
						}
						if err := json.Unmarshal(wire, &document); err != nil {
							t.Fatal(err)
						}
						for field, values := range map[string]map[string]any{
							testForProvider: document.Spec.ForProvider, testInitProvider: document.Spec.InitProvider, "atProvider": document.Status.AtProvider,
						} {
							t.Run(field, func(t *testing.T) { assertPoolValue(t, values, "allowedPools", tc.want) })
						}
					})
					initOnly := decodeVirtualKeyPools(t, factory, fmt.Sprintf(`{"spec":{"initProvider":%s}}`, tc.fields))
					for field, getter := range map[string]func() (map[string]any, error){
						"parameters": key.GetParameters, "initParameters": initOnly.GetInitParameters, "observation": key.GetObservation,
					} {
						t.Run(field, func(t *testing.T) {
							values, err := getter()
							if err != nil {
								t.Fatal(err)
							}
							assertPoolValue(t, values, "allowed_pools", tc.want)
						})
					}
				})
			}
		})
	}
}

func TestVirtualKeyPoolsMerge(t *testing.T) {
	for scope, factory := range virtualKeyPoolFactories {
		t.Run(scope, func(t *testing.T) {
			for _, tc := range []struct{ name, forProvider, initProvider, want string }{
				{"emptyForProviderWins", `{"allowedPools":[]}`, `{"allowedPools":["initial"]}`, `[]`},
				{"nonemptyForProviderWins", `{"allowedPools":["desired"]}`, `{"allowedPools":[]}`, `["desired"]`},
				{"emptyInitProviderUsed", `{}`, `{"allowedPools":[]}`, `[]`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					key := decodeVirtualKeyPools(t, factory, fmt.Sprintf(`{"spec":{"forProvider":%s,"initProvider":%s}}`, tc.forProvider, tc.initProvider))
					values, err := key.GetMergedParameters(true)
					if err != nil {
						t.Fatal(err)
					}
					assertPoolValue(t, values, "allowed_pools", tc.want)
				})
			}
		})
	}
}

func TestVirtualKeyPoolsLateInitializePreservesExplicitEmpty(t *testing.T) {
	for scope, factory := range virtualKeyPoolFactories {
		t.Run(scope, func(t *testing.T) {
			key := decodeVirtualKeyPools(t, factory, `{"spec":{"forProvider":{"allowedPools":[]}}}`)
			if _, err := key.LateInitialize([]byte(`{"allowed_pools":["observed"]}`)); err != nil {
				t.Fatal(err)
			}
			values, err := key.GetParameters()
			if err != nil {
				t.Fatal(err)
			}
			assertPoolValue(t, values, "allowed_pools", `[]`)
		})
	}
}

package config

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	schemacel "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

const (
	testDefaultNamespace   = "default"
	testManagementPolicies = "managementPolicies"
	testExpiresAtSample    = "2027-01-01T00:00:00Z"
	testHookTap            = "tap"
	testHookGate           = "gate"
	testPromptNo           = "no"
	testPromptRO           = "ro"
	testPromptRW           = "rw"
)

func TestPackagedVirtualKeyRejectsConflictingExpiry(t *testing.T) {
	for _, group := range []string{testClusterGroup, testNamespacedGroup} {
		t.Run(group, func(t *testing.T) {
			structural := structuralSchema(t, servedSchema(t, group+"_virtualkeys", "v1alpha1"))
			validator := schemacel.NewValidator(structural, true, 1_000_000)

			buildObj := func(forAt, forIn, initAt, initIn string) map[string]any {
				ref := map[string]any{testFieldName: "connection"}
				if group == testClusterGroup {
					ref["namespace"] = testDefaultNamespace
				}
				forP := map[string]any{testFieldName: "vk-expiry"}
				if forAt != "" {
					forP["expiresAt"] = forAt
				}
				if forIn != "" {
					forP["expiresIn"] = forIn
				}
				spec := map[string]any{
					testManagementPolicies:       []any{"*"},
					testForProvider:              forP,
					"writeConnectionSecretToRef": ref,
				}
				if initAt != "" || initIn != "" {
					initP := map[string]any{}
					if initAt != "" {
						initP["expiresAt"] = initAt
					}
					if initIn != "" {
						initP["expiresIn"] = initIn
					}
					spec[testInitProvider] = initP
				}
				return map[string]any{"spec": spec}
			}

			for _, tc := range []struct {
				name                         string
				forAt, forIn, initAt, initIn string
				allow                        bool
			}{
				{"only expiresAt", testExpiresAtSample, "", "", "", true},
				{"only expiresIn", "", "1h", "", "", true},
				{"only init expiresIn", "", "", "", "1h", true},
				{"both in forProvider", testExpiresAtSample, "1h", "", "", false},
				{"forProvider expiresAt and initProvider expiresIn", testExpiresAtSample, "", "", "1h", false},
				{"initProvider expiresAt and forProvider expiresIn", "", "1h", testExpiresAtSample, "", false},
				{"both in initProvider", "", "", testExpiresAtSample, "1h", false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					errs, _ := validator.Validate(t.Context(), field.NewPath(""), structural, buildObj(tc.forAt, tc.forIn, tc.initAt, tc.initIn), nil, 1_000_000)
					if tc.allow && len(errs) == 0 {
						return
					}
					if !tc.allow && len(errs) > 0 && strings.Contains(errs[0].Detail, "mutually exclusive") {
						return
					}
					t.Fatalf("allow=%t errs=%v", tc.allow, errs)
				})
			}
		})
	}
}

func TestPackagedHookAdmissionAndEnums(t *testing.T) {
	for _, group := range []string{testClusterGroup, testNamespacedGroup} {
		t.Run(group, func(t *testing.T) {
			props := servedSchema(t, group+"_hooks", "v1alpha1")
			structural := structuralSchema(t, props)
			validator := schemacel.NewValidator(structural, true, 1_000_000)

			// Verify enum restrictions in both forProvider and initProvider.
			for _, branch := range []string{testForProvider, testInitProvider} {
				branchProps := props.Properties["spec"].Properties[branch].Properties
				for fieldName, badVal := range map[string]string{
					"kind":   "bogus",
					"prompt": "admin",
					"user":   "rw",
				} {
					v := admissionValidator(t, ptrProp(branchProps[fieldName]))
					if errs := validation.ValidateCustomResource(field.NewPath(branch, fieldName), badVal, v); len(errs) == 0 {
						t.Fatalf("%s.%s accepted invalid enum %q", branch, fieldName, badVal)
					}
				}
			}

			for branch, branchProps := range map[string]map[string]apiextensionsv1.JSONSchemaProps{
				"spec.forProvider":  props.Properties["spec"].Properties[testForProvider].Properties,
				"spec.initProvider": props.Properties["spec"].Properties[testInitProvider].Properties,
				"status.atProvider": props.Properties["status"].Properties["atProvider"].Properties,
			} {
				for fieldName, want := range map[string][]string{
					"prompt": {testPromptNo, testPromptRO, testPromptRW},
					"user":   {testPromptNo, testPromptRO},
				} {
					t.Run(branch+"."+fieldName, func(t *testing.T) {
						assertStringEnum(t, ptrProp(branchProps[fieldName]), want)
					})
				}
			}

			buildHook := func(forKind, forPrompt, initKind, initPrompt string) map[string]any {
				forP := map[string]any{"module": "audit"}
				if forKind != "" {
					forP["kind"] = forKind
				}
				if forPrompt != "" {
					forP["prompt"] = forPrompt
				}
				spec := map[string]any{
					testManagementPolicies: []any{"*"},
					testForProvider:        forP,
				}
				if initKind != "" || initPrompt != "" {
					initP := map[string]any{}
					if initKind != "" {
						initP["kind"] = initKind
					}
					if initPrompt != "" {
						initP["prompt"] = initPrompt
					}
					spec[testInitProvider] = initP
				}
				return map[string]any{"spec": spec}
			}

			for _, tc := range []struct {
				name                                     string
				forKind, forPrompt, initKind, initPrompt string
				allow                                    bool
			}{
				{"tap with ro allowed", testHookTap, testPromptRO, "", "", true},
				{"gate with rw allowed", testHookGate, testPromptRW, "", "", true},
				{"forProvider tap overrides initProvider gate with rw", testHookTap, testPromptRW, testHookGate, "", false},
				{"forProvider tap with initProvider rw", testHookTap, "", "", testPromptRW, false},
				{"initProvider tap with forProvider rw", "", testPromptRW, testHookTap, "", false},
				{"initProvider tap with initProvider rw", "", "", testHookTap, testPromptRW, false},
				{"forProvider gate overrides initProvider tap with rw", testHookGate, testPromptRW, testHookTap, "", true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					errs, _ := validator.Validate(t.Context(), field.NewPath(""), structural, buildHook(tc.forKind, tc.forPrompt, tc.initKind, tc.initPrompt), nil, 1_000_000)
					if tc.allow && len(errs) == 0 {
						return
					}
					if !tc.allow && len(errs) > 0 && strings.Contains(errs[0].Detail, "tap hooks cannot use prompt rw") {
						return
					}
					t.Fatalf("allow=%t errs=%v", tc.allow, errs)
				})
			}
		})
	}
}

func ptrProp[T any](v T) *T { return &v }

// An unquoted no loads from YAML as the boolean false, so check both the
// decoded enum entries and the values that schema validation admits.
func assertStringEnum(t *testing.T, props *apiextensionsv1.JSONSchemaProps, want []string) {
	t.Helper()
	got := make([]string, 0, len(props.Enum))
	for _, encoded := range props.Enum {
		var value string
		if err := json.Unmarshal(encoded.Raw, &value); err != nil {
			t.Errorf("enum entry %s is not a string: %v", encoded.Raw, err)
			continue
		}
		got = append(got, value)
	}
	if !slices.Equal(got, want) {
		t.Errorf("enum = %q; want %q", got, want)
	}
	v := admissionValidator(t, props)
	for _, value := range want {
		if errs := validation.ValidateCustomResource(field.NewPath("value"), value, v); len(errs) != 0 {
			t.Errorf("rejected valid value %q: %v", value, errs)
		}
	}
	if errs := validation.ValidateCustomResource(field.NewPath("value"), "admin", v); len(errs) == 0 {
		t.Error("accepted an invalid value")
	}
}

func TestPackagedVirtualKeyRejectsCrossBranchEffectiveIssueChange(t *testing.T) {
	issued := map[string]any{"atProvider": map[string]any{"issuedPublicId": "AKIAEXAMPLE"}}
	for _, group := range []string{testClusterGroup, testNamespacedGroup} {
		t.Run(group, func(t *testing.T) {
			structural := structuralSchema(t, servedSchema(t, group+"_virtualkeys", "v1alpha1"))
			validator := schemacel.NewValidator(structural, true, 1_000_000)

			build := func(forIssue, initIssue string) map[string]any {
				ref := map[string]any{testFieldName: "connection"}
				if group == testClusterGroup {
					ref["namespace"] = testDefaultNamespace
				}
				forP := map[string]any{testFieldName: "checkout"}
				if forIssue != "" {
					forP["issue"] = forIssue
				}
				spec := map[string]any{
					testManagementPolicies:       []any{"*"},
					testForProvider:              forP,
					"writeConnectionSecretToRef": ref,
				}
				if initIssue != "" {
					spec[testInitProvider] = map[string]any{"issue": initIssue}
				}
				return map[string]any{"spec": spec, "status": issued}
			}

			// M6 regression: adding forProvider.issue=sigv4 when initProvider.issue was already set
			// changes effective issue and must be rejected.
			errs, _ := validator.Validate(t.Context(), field.NewPath(""), structural, build(testIssueSigV4, testIssueOther), build("", testIssueOther), 1_000_000)
			if len(errs) == 0 {
				t.Fatal("adding forProvider.issue when initProvider.issue was set should be rejected")
			}

			// Legacy migration when neither branch had issue remains allowed.
			errs, _ = validator.Validate(t.Context(), field.NewPath(""), structural, build(testIssueSigV4, ""), build("", ""), 1_000_000)
			if len(errs) != 0 {
				t.Fatalf("valid legacy migration rejected: %v", errs)
			}
		})
	}
}

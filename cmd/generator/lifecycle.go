package main

import (
	"bytes"
	"fmt"
	"os"
	"slices"
	"strings"
)

func setExampleNamespace(path string) error {
	data, err := os.ReadFile(path) //nolint:gosec // path is under the generated examples directory
	if err != nil {
		return err
	}
	from := []byte("\n  namespace: crossplane-system\n")
	if bytes.Count(data, from) != 1 {
		return fmt.Errorf("expected one generated namespace in %s", path)
	}
	return os.WriteFile(path, bytes.Replace(data, from, []byte("\n  namespace: default\n"), 1), 0o600) //nolint:gosec // path is under the generated examples directory
}

const (
	scopeCluster    = "cluster"
	scopeNamespaced = "namespaced"
)

func addExampleConnectionSecret(path, scope string) error {
	data, err := os.ReadFile(path) //nolint:gosec // path is constructed under the generated examples directory
	if err != nil {
		return err
	}
	const spec = "\nspec:\n"
	if bytes.Count(data, []byte(spec)) != 1 {
		return fmt.Errorf("expected one managed resource spec in %s", path)
	}
	ref := "  writeConnectionSecretToRef:\n    name: app-connection\n"
	if scope == scopeCluster {
		ref += "    namespace: crossplane-system\n"
	}
	return os.WriteFile(path, bytes.Replace(data, []byte(spec), []byte(spec+ref), 1), 0o600) //nolint:gosec // path is constructed under the generated examples directory
}

func controllerReplacements() []replacement {
	const file = "zz_controller.go"
	const limiterImport = `"github.com/crossplane/crossplane-runtime/v2/pkg/ratelimiter"`
	const featureImport = `features "github.com/GetBusbar/busbar-iac-crossplane/internal/features"`
	return []replacement{
		{file, "\t" + limiterImport + "\n", "", 1},
		{file, featureImport, `busbarcontroller "github.com/GetBusbar/busbar-iac-crossplane/internal/controller"` + "\n\t" + featureImport, 1},
		{file, "\topts := []managed.ReconcilerOption{", "\tstore := busbarcontroller.NewWorkspaceStore(o.Logger, o.Features)\n\topts := []managed.ReconcilerOption{", 1},
		{file, "tjcontroller.NewConnector(mgr.GetClient(), o.WorkspaceStore,", "busbarcontroller.NewConnector(mgr.GetClient(), store,", 1},
		{file, "terraform.NewWorkspaceFinalizer(o.WorkspaceStore,", "terraform.NewWorkspaceFinalizer(store,", 1},
		{file, "ratelimiter.NewReconciler(name, r, o.GlobalRateLimiter)", "busbarcontroller.LimitReconcile(r, o.GlobalRateLimiter)", 1},
	}
}

func gatedControllerReplacements(kind string) []replacement {
	gvkName := map[string]string{
		"config":     "Config",
		"hook":       "Hook",
		"virtualkey": "VirtualKey",
	}[kind]
	old := fmt.Sprintf("o.Options.Gate.Register(func() {\n\t\tif err := Setup(mgr, o); err != nil {\n\t\t\tmgr.GetLogger().Error(err, \"unable to setup reconciler\", \"gvk\", v1alpha1.%s_GroupVersionKind.String())\n\t\t}\n\t}, v1alpha1.%s_GroupVersionKind)\n\treturn nil", gvkName, gvkName)
	next := fmt.Sprintf("return busbarcontroller.RegisterGatedSetup(mgr, o.Logger, o.Options.Gate, func() error {\n\t\treturn Setup(mgr, o)\n\t}, \"unable to setup reconciler\", v1alpha1.%s_GroupVersionKind)", gvkName)
	return []replacement{{"zz_controller.go", old, next, 1}}
}

func namespacedHookControllerReplacements() []replacement {
	return []replacement{
		{"zz_controller.go", "managed.NewNameAsExternalName(mgr.GetClient())", "busbarcontroller.NewNamespacedHookExternalName(mgr.GetClient())", 1},
	}
}

func lifecycleReplacements(scope string) []replacement {
	const virtualKeyTypes = "zz_virtualkey_types.go"
	const hookTypes = "zz_hook_types.go"
	replacements := []replacement{
		{virtualKeyTypes, "Immutable; changing it replaces the key.", "Immutable; replace the managed resource to change it.", 30},
		{virtualKeyTypes, "Immutable; changing them replaces the key.", "Immutable; replace the managed resource to change them.", 6},
		{hookTypes, "Immutable grant; changing it replaces the hook.", "Immutable grant; replace the managed resource to change it.", 6},
		{hookTypes, "Changing the grant replaces the hook.", "Replace the managed resource to change the grant.", 12},
		{hookTypes, "revokes access by replacing the hook.", "revokes access; replace the managed resource to change it.", 12},
		{hookTypes, "changing them replaces the hook", "replace the managed resource to change them", 1},
	}
	virtualKeyImmutable := []string{"allowedPools", "expiresAt", "expiresIn", "issue", "labels", "name"}
	replacements = append(replacements, immutableResource("VirtualKey", virtualKeyImmutable, scope)...)
	// Pinning an observed enabled=true would undo a later out-of-band disable, so
	// late initialization skips enabled even though the field stays mutable.
	replacements = append(replacements, lateInitReplacement("virtualkey", slices.Concat(virtualKeyImmutable, []string{"enabled"})))
	const virtualKey = "type VirtualKey struct {"
	replacements = append(replacements, replacement{virtualKeyTypes, virtualKey, virtualKeyIssueValidations() + "\n" + virtualKey, 1})
	replacements = append(replacements, hookEnumValidations()...)
	hookImmutable := []string{"kind", "prompt", "user"}
	replacements = append(replacements, immutableResource("Hook", hookImmutable, scope)...)
	return append(replacements, lateInitReplacement("hook", hookImmutable))
}

func hookEnumValidations() []replacement {
	const hookTypes = "zz_hook_types.go"
	return []replacement{
		{hookTypes, "\tKind *string", "\t// +kubebuilder:validation:Enum=tap;gate\n\tKind *string", 3},
		{hookTypes, "\tPrompt *string", "\t// +kubebuilder:validation:Enum=no;ro;rw\n\tPrompt *string", 3},
		{hookTypes, "\tUser *string", "\t// +kubebuilder:validation:Enum=no;ro\n\tUser *string", 3},
	}
}

func immutableResource(kind string, fields []string, scope string) []replacement {
	file := "zz_" + strings.ToLower(kind) + "_types.go"
	rules := make([]string, 0, len(fields))
	hasNew, hasOld := make([]string, 0, len(fields)), make([]string, 0, len(fields))
	for _, field := range fields {
		if kind == "VirtualKey" && field == "issue" {
			continue // Root validation can see the migration status. Late initialization still excludes issue.
		}
		current, previous := "self."+field, "oldSelf."+field
		rules = append(rules, validation("has("+current+") == has("+previous+") && (!has("+current+") || "+current+" == "+previous+")", field+" is immutable. Replace the managed resource to change it."))
		hasNew = append(hasNew, "!has(self.initProvider."+field+")")
		hasOld = append(hasOld, "!has(oldSelf.initProvider."+field+")")
	}
	spec := validation("has(self.initProvider) == has(oldSelf.initProvider) || (has(self.initProvider) ? "+strings.Join(hasNew, " && ")+" : "+strings.Join(hasOld, " && ")+")", "Initial immutable fields cannot be added or removed. Replace the managed resource to change them.")
	if kind == "VirtualKey" {
		spec = connectionSecretValidation(scope) + "\n" + virtualKeyExpiryValidation() + "\n" + spec
	}
	if kind == "Hook" {
		spec = hookGrantCombinationValidation() + "\n" + spec
	}
	replacements := make([]replacement, 0, 3)
	for _, suffix := range []string{"InitParameters", "Parameters", "Spec"} {
		old := "type " + kind + suffix + " struct {"
		markers := strings.Join(rules, "\n")
		if suffix == "Spec" {
			markers = spec
		}
		replacements = append(replacements, replacement{file, old, markers + "\n" + old, 1})
	}
	return replacements
}

func virtualKeyExpiryValidation() string {
	hasAt := "(has(self.forProvider.expiresAt) || (has(self.initProvider) && has(self.initProvider.expiresAt)))"
	hasIn := "(has(self.forProvider.expiresIn) || (has(self.initProvider) && has(self.initProvider.expiresIn)))"
	return validation("!("+hasAt+" && "+hasIn+")", "expiresAt and expiresIn are mutually exclusive.")
}

func hookGrantCombinationValidation() string {
	kind := "(has(self.forProvider.kind) ? self.forProvider.kind == 'tap' : (has(self.initProvider) && has(self.initProvider.kind) && self.initProvider.kind == 'tap'))"
	prompt := "(has(self.forProvider.prompt) ? self.forProvider.prompt == 'rw' : (has(self.initProvider) && has(self.initProvider.prompt) && self.initProvider.prompt == 'rw'))"
	return validation("!("+kind+" && "+prompt+")", "tap hooks cannot use prompt rw.")
}

func virtualKeyIssueValidations() string {
	const issued = "has(oldSelf.status) && has(oldSelf.status.atProvider) && has(oldSelf.status.atProvider.issuedPublicId) && size(oldSelf.status.atProvider.issuedPublicId) > 0"
	const message = "issue is immutable. Replace the managed resource to change it."
	previousFor := "has(oldSelf.spec.forProvider.issue)"
	previousInit := "(has(oldSelf.spec.initProvider) && has(oldSelf.spec.initProvider.issue))"
	noPriorIssue := "(!" + previousFor + " && !" + previousInit + ")"
	forProvider := validation(
		"(has(self.spec.forProvider.issue) == "+previousFor+" && (!has(self.spec.forProvider.issue) || self.spec.forProvider.issue == oldSelf.spec.forProvider.issue)) || "+
			"("+noPriorIssue+" && has(self.spec.forProvider.issue) && self.spec.forProvider.issue == 'sigv4' && "+issued+")", message)
	current := "(has(self.spec.initProvider) && has(self.spec.initProvider.issue))"
	initProvider := validation(
		"("+current+" == "+previousInit+" && (!"+current+" || self.spec.initProvider.issue == oldSelf.spec.initProvider.issue)) || "+
			"("+noPriorIssue+" && "+current+" && self.spec.initProvider.issue == 'sigv4' && "+issued+")", message)
	hasCurrent := "(has(self.spec.forProvider.issue) || " + current + ")"
	effectiveCurrent := "(has(self.spec.forProvider.issue) ? self.spec.forProvider.issue : self.spec.initProvider.issue)"
	hasPrevious := "(" + previousFor + " || " + previousInit + ")"
	effectivePrevious := "(has(oldSelf.spec.forProvider.issue) ? oldSelf.spec.forProvider.issue : oldSelf.spec.initProvider.issue)"
	effective := validation(
		"("+hasCurrent+" == "+hasPrevious+" && (!"+hasCurrent+" || "+effectiveCurrent+" == "+effectivePrevious+")) || (!"+hasPrevious+" && "+hasCurrent+" && "+effectiveCurrent+" == 'sigv4' && "+issued+")", message)
	return forProvider + "\n" + initProvider + "\n" + effective
}

func validation(rule, message string) string {
	return fmt.Sprintf("// +kubebuilder:validation:XValidation:rule=%q,message=%q", rule, message)
}

func connectionSecretValidation(scope string) string {
	rule := "(has(self.managementPolicies) && !('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies)) || (has(self.writeConnectionSecretToRef) && size(self.writeConnectionSecretToRef.name) > 0"
	if scope == scopeCluster {
		rule += " && size(self.writeConnectionSecretToRef.namespace) > 0"
	}
	return validation(rule+")", "VirtualKey creation requires writeConnectionSecretToRef.")
}

func lateInitReplacement(kind string, fields []string) replacement {
	const prefix = "opts := []resource.GenericLateInitializerOption{"
	const filter = "resource.WithZeroValueJSONOmitEmptyFilter(resource.CNameWildcard)"
	next := prefix + "\n" + filter + ",\n"
	for _, field := range fields {
		next += fmt.Sprintf("resource.WithNameFilter(%q),\n", strings.ToUpper(field[:1])+field[1:])
	}
	return replacement{"zz_" + kind + "_terraformed.go", normalize(prefix + filter + "}"), normalize(next + "}"), 1}
}

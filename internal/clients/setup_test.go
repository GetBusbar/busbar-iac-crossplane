package clients

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	xpmeta "github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apisCluster "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster"
	clusterbusbar "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/busbar/v1alpha1"
	clusterv1beta1 "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/v1beta1"
	apisNamespaced "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced"
	namespacedbusbar "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/busbar/v1alpha1"
	namespacedv1beta1 "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/v1beta1"
)

func credentialSecret(namespace, token string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "busbar-creds", Namespace: namespace},
		Data:       map[string][]byte{"credentials": []byte(`{"endpoint":"https://busbar.test","token":"` + token + `"}`)},
	}
}

func secretCredentials(namespace string) namespacedv1beta1.ProviderConfigSpec {
	return namespacedv1beta1.ProviderConfigSpec{Credentials: namespacedv1beta1.NamespacedProviderCredentials{
		Source: xpv1.CredentialsSourceSecret,
		CommonCredentialSelectors: xpv1.CommonCredentialSelectors{SecretRef: &xpv1.SecretKeySelector{
			SecretReference: xpv1.SecretReference{Name: "busbar-creds", Namespace: namespace},
			Key:             "credentials",
		}},
	}}
}

func clusterSecretCredentials(namespace string, allowedNamespaces ...string) namespacedv1beta1.ClusterProviderConfigSpec {
	return namespacedv1beta1.ClusterProviderConfigSpec{
		Credentials:       namespacedv1beta1.ProviderCredentials(secretCredentials(namespace).Credentials),
		AllowedNamespaces: allowedNamespaces,
	}
}

func newClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, apisCluster.AddToScheme, apisNamespaced.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	// Map scopes as the API server does, so that a namespace given for a
	// cluster-scoped object is ignored.
	mapper := meta.NewDefaultRESTMapper(nil)
	for gvk := range scheme.AllKnownTypes() {
		scope := meta.RESTScopeNamespace
		if gvk.Group == "busbar.crossplane.io" || gvk.Group == "busbar.busbar.crossplane.io" || gvk.Kind == testClusterProviderConfig || gvk.Kind == "ClusterProviderConfigList" {
			scope = meta.RESTScopeRoot
		}
		mapper.Add(gvk, scope)
	}
	return clusterScopeClient{fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).WithObjects(objects...).Build()}
}

// clusterScopeClient drops the namespace from reads of cluster-scoped objects,
// as the API server does; the fake client keys every object by namespace.
type clusterScopeClient struct{ client.Client }

func (c clusterScopeClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if namespaced, err := c.IsObjectNamespaced(obj); err == nil && !namespaced {
		key.Namespace = ""
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

const testProxy = "http://127.0.0.1:1"

func setupWithProxy(t *testing.T, c client.Client, mg resource.Managed, proxy string) (terraform.Setup, error) {
	t.Helper()
	ps, err := TerraformSetupBuilder("1.5.7", "getbusbar/busbar", "0.1.0", c, proxy, true)(context.Background(), c, mg)
	if err != nil {
		return terraform.Setup{}, err
	}
	if ps.Version != "1.5.7" || ps.Requirement.Source != "getbusbar/busbar" || ps.Requirement.Version != "0.1.0" {
		t.Fatalf("terraform setup = %#v; want the configured Terraform and provider versions", ps)
	}
	return ps, nil
}

func setup(t *testing.T, c client.Client, mg resource.Managed) (terraform.Setup, error) {
	t.Helper()
	return setupWithProxy(t, c, mg, testProxy)
}

func TestSetupClusterScopedProviderConfig(t *testing.T) {
	spec := secretCredentials("crossplane-system")
	pc := &clusterv1beta1.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: testDefault},
		Spec: clusterv1beta1.ProviderConfigSpec{Credentials: clusterv1beta1.ProviderCredentials{
			Source:                    spec.Credentials.Source,
			CommonCredentialSelectors: spec.Credentials.CommonCredentialSelectors,
		}},
	}
	mg := &clusterbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, UID: "uid-1"}}
	mg.SetProviderConfigReference(&xpv1.Reference{Name: testDefault})
	c := newClient(t, pc, credentialSecret("crossplane-system", "admin"))

	got, err := setup(t, c, mg)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{keyEndpoint: "https://busbar.test", keyToken: "admin"}; !reflect.DeepEqual(map[string]any(got.Configuration), want) {
		t.Fatalf("configuration = %v; want %v", got.Configuration, want)
	}
	if got.ClientMetadata[NamespaceOwned] != "" {
		t.Fatalf("cluster-scoped ClientMetadata[%q] = %q; want empty", NamespaceOwned, got.ClientMetadata[NamespaceOwned])
	}
	usages := &clusterv1beta1.ProviderConfigUsageList{}
	if err := c.List(context.Background(), usages); err != nil {
		t.Fatal(err)
	}
	if len(usages.Items) != 1 || usages.Items[0].ProviderConfigReference.Name != testDefault || usages.Items[0].ResourceReference.Name != testKey {
		t.Fatalf("provider config usages = %#v; want one usage of default by key", usages.Items)
	}
}

func TestSetupClusterScopedErrors(t *testing.T) {
	withRef := &clusterbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey}}
	withRef.SetProviderConfigReference(&xpv1.Reference{Name: testMissing})
	for name, tc := range map[string]struct {
		mg   resource.Managed
		want string
	}{
		"no reference":       {mg: &clusterbusbar.VirtualKey{}, want: errNoProviderConfig},
		"missing config":     {mg: withRef, want: errGetProviderConfig},
		"not managed at all": {mg: nil, want: "resource is not a managed resource"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := setup(t, newClient(t), tc.mg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("setup error = %v; want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestSetupNamespacedProviderConfigReadsOnlyItsOwnNamespace(t *testing.T) {
	t.Setenv(envAllowedEndpointHosts, "")
	// The ProviderConfig names another namespace's Secret. The provider must
	// refuse it clearly, never reading the other namespace or silently
	// substituting a same-named Secret from its own namespace.
	pc := &namespacedv1beta1.ProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: testDefault, Namespace: testTeamA}, Spec: secretCredentials("team-b")}
	mg := &namespacedbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, Namespace: testTeamA, UID: "uid-2"}}
	mg.SetProviderConfigReference(&xpv1.ProviderConfigReference{Kind: testProviderConfig, Name: testDefault})
	c := newClient(t, pc, credentialSecret(testTeamA, "team-a-token"), credentialSecret("team-b", "team-b-token"))

	if got, err := setup(t, c, mg); err == nil || !strings.Contains(err.Error(), errNamespacedSecretRef) || !strings.Contains(err.Error(), `"team-b"`) {
		t.Fatalf("setup = (%v, %v); want a secretRef namespace mismatch error", got, err)
	}

	// An empty or matching namespace reads the Secret from the ProviderConfig's namespace.
	for _, ref := range []string{"", testTeamA} {
		current := &namespacedv1beta1.ProviderConfig{}
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(pc), current); err != nil {
			t.Fatal(err)
		}
		current.Spec.Credentials.SecretRef.Namespace = ref
		if err := c.Update(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		got, err := setup(t, c, mg)
		if err != nil {
			t.Fatalf("secretRef namespace %q: %v", ref, err)
		}
		if got.Configuration["token"] != "team-a-token" {
			t.Fatalf("secretRef namespace %q: token = %v; want the Secret from the managed resource's namespace", ref, got.Configuration["token"])
		}
		if got.ClientMetadata[NamespaceOwned] != testProxy {
			t.Fatalf("secretRef namespace %q: ClientMetadata[%q] = %q; want %q", ref, NamespaceOwned, got.ClientMetadata[NamespaceOwned], testProxy)
		}
	}
	usages := &namespacedv1beta1.ProviderConfigUsageList{}
	if err := c.List(context.Background(), usages, client.InNamespace(testTeamA)); err != nil {
		t.Fatal(err)
	}
	if len(usages.Items) != 1 || usages.Items[0].ProviderConfigReference.Name != testDefault {
		t.Fatalf("provider config usages = %#v; want one usage of default", usages.Items)
	}
}

func TestSetupClusterProviderConfigKeepsSecretNamespace(t *testing.T) {
	pc := &namespacedv1beta1.ClusterProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: testShared}, Spec: clusterSecretCredentials("crossplane-system", testTeamA)}
	mg := &namespacedbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, Namespace: testTeamA, UID: "uid-3"}}
	mg.SetProviderConfigReference(&xpv1.ProviderConfigReference{Kind: testClusterProviderConfig, Name: testShared})
	c := newClient(t, pc, credentialSecret("crossplane-system", "admin"), credentialSecret(testTeamA, "team-a-token"))

	got, err := setup(t, c, mg)
	if err != nil {
		t.Fatal(err)
	}
	if got.Configuration["token"] != "admin" {
		t.Fatalf("token = %v; want the Secret named by the ClusterProviderConfig", got.Configuration["token"])
	}
	if got.ClientMetadata[NamespaceOwned] != "" {
		t.Fatalf("ClusterProviderConfig ClientMetadata[%q] = %q; want empty", NamespaceOwned, got.ClientMetadata[NamespaceOwned])
	}
}

func TestSetupNamespacedErrors(t *testing.T) {
	ref := func(kind, name string) resource.Managed {
		mg := &namespacedbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, Namespace: testTeamA, UID: "uid-4"}}
		mg.SetProviderConfigReference(&xpv1.ProviderConfigReference{Kind: kind, Name: name})
		return mg
	}
	usage := &namespacedv1beta1.ProviderConfigUsage{ObjectMeta: metav1.ObjectMeta{Name: "usage", Namespace: testTeamA}}
	brokenSecret := credentialSecret(testTeamA, "x")
	brokenSecret.Data["credentials"] = []byte(`{"token":42}`)
	for name, tc := range map[string]struct {
		mg      resource.Managed
		objects []client.Object
		want    string
	}{
		"no reference":          {mg: &namespacedbusbar.VirtualKey{}, want: errNoProviderConfig},
		"unknown kind":          {mg: ref("Unknown", testDefault), want: "unknown GVK for ProviderConfig"},
		"not a provider config": {mg: ref("ProviderConfigUsage", "usage"), objects: []client.Object{usage}, want: "unknown provider config type"},
		"missing config":        {mg: ref(testProviderConfig, testDefault), want: errGetProviderConfig},
		"missing secret": {mg: ref(testProviderConfig, testDefault), objects: []client.Object{
			&namespacedv1beta1.ProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: testDefault, Namespace: testTeamA}, Spec: secretCredentials(testTeamA)},
		}, want: errExtractCredentials},
		// A Secret source without a reference must fail, not dereference nil.
		"missing secret reference": {mg: ref(testProviderConfig, testDefault), objects: []client.Object{
			&namespacedv1beta1.ProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: testDefault, Namespace: testTeamA}, Spec: namespacedv1beta1.ProviderConfigSpec{Credentials: namespacedv1beta1.NamespacedProviderCredentials{Source: xpv1.CredentialsSourceSecret}}},
		}, want: "cannot extract from secret key when none specified"},
		"invalid credentials": {mg: ref(testProviderConfig, testDefault), objects: []client.Object{
			&namespacedv1beta1.ProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: testDefault, Namespace: testTeamA}, Spec: secretCredentials(testTeamA)},
			brokenSecret,
		}, want: "invalid credential type for token"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := setup(t, newClient(t, tc.objects...), tc.mg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("setup error = %v; want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestToSharedPCSpecNil(t *testing.T) {
	if spec := toSharedPCSpec(nil); spec != nil {
		t.Fatalf("toSharedPCSpec(nil) = %v; want nil", spec)
	}
}

func TestSetupLegacyProviderConfigWithoutCredentials(t *testing.T) {
	pc := &clusterv1beta1.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: testDefault},
		Spec: clusterv1beta1.ProviderConfigSpec{Credentials: clusterv1beta1.ProviderCredentials{
			Source: xpv1.CredentialsSourceNone,
		}},
	}
	mg := &clusterbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, UID: "uid-none-legacy"}}
	mg.SetProviderConfigReference(&xpv1.Reference{Name: testDefault})
	c := newClient(t, pc)
	got, err := setup(t, c, mg)
	if err != nil || len(got.Configuration) != 0 || got.ClientMetadata[NamespaceOwned] != "" {
		t.Fatalf("setup with source None = %#v, %v; want empty configuration, no NamespaceOwned metadata, and no error", got, err)
	}
	usages := &clusterv1beta1.ProviderConfigUsageList{}
	if err := c.List(context.Background(), usages); err != nil {
		t.Fatal(err)
	}
	if len(usages.Items) != 1 || usages.Items[0].ProviderConfigReference.Name != testDefault || usages.Items[0].ResourceReference.Name != testKey {
		t.Fatalf("provider config usages = %#v; want default tracked for key", usages.Items)
	}
}

func TestSetupSharedProviderConfigWithoutCredentials(t *testing.T) {
	pc := &namespacedv1beta1.ClusterProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: testShared},
		Spec: namespacedv1beta1.ClusterProviderConfigSpec{
			Credentials: namespacedv1beta1.ProviderCredentials{
				Source: xpv1.CredentialsSourceNone,
			},
			AllowedNamespaces: []string{testTeamA},
		},
	}
	mg := &namespacedbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, Namespace: testTeamA, UID: "uid-none-shared"}}
	mg.SetProviderConfigReference(&xpv1.ProviderConfigReference{Kind: testClusterProviderConfig, Name: testShared})
	c := newClient(t, pc)
	got, err := setup(t, c, mg)
	if err != nil || len(got.Configuration) != 0 || got.ClientMetadata[NamespaceOwned] != "" {
		t.Fatalf("setup with source None = %#v, %v; want empty configuration, no NamespaceOwned metadata, and no error", got, err)
	}
	usages := &namespacedv1beta1.ProviderConfigUsageList{}
	if err := c.List(context.Background(), usages, client.InNamespace(testTeamA)); err != nil {
		t.Fatal(err)
	}
	if len(usages.Items) != 1 || usages.Items[0].ProviderConfigReference.Name != testShared || usages.Items[0].ProviderConfigReference.Kind != testClusterProviderConfig || usages.Items[0].ResourceReference.Name != testKey {
		t.Fatalf("provider config usages = %#v; want shared tracked for key", usages.Items)
	}
}

func TestSetupNamespacedProviderConfigRejectsNoCredentials(t *testing.T) {
	pc := &namespacedv1beta1.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: testDefault, Namespace: testTeamA},
		Spec: namespacedv1beta1.ProviderConfigSpec{Credentials: namespacedv1beta1.NamespacedProviderCredentials{
			Source: xpv1.CredentialsSourceNone,
		}},
	}
	mg := &namespacedbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, Namespace: testTeamA, UID: "uid-none-local"}}
	mg.SetProviderConfigReference(&xpv1.ProviderConfigReference{Kind: testProviderConfig, Name: testDefault})
	const want = "credential source None requires a cluster-scoped provider configuration"
	if _, err := setup(t, newClient(t, pc), mg); err == nil || err.Error() != want {
		t.Fatalf("setup error = %v; want %q", err, want)
	}
}

// A namespace-owned ProviderConfig must not reach the provider pod's
// environment or filesystem, either as a credential source or through the
// Terraform provider's BUSBAR_ENDPOINT/BUSBAR_ADMIN_TOKEN fallback.
func TestSetupNamespacedProviderConfigRejectsProcessCredentials(t *testing.T) {
	mg := func() resource.Managed {
		mg := &namespacedbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, Namespace: testTeamA, UID: "uid-process"}}
		mg.SetProviderConfigReference(&xpv1.ProviderConfigReference{Kind: testProviderConfig, Name: testDefault})
		return mg
	}
	t.Setenv("BUSBAR_TEST_CREDENTIALS", `{"endpoint":"https://busbar.test","token":"admin"}`)
	for name, selectors := range map[xpv1.CredentialsSource]xpv1.CommonCredentialSelectors{
		xpv1.CredentialsSourceEnvironment: {Env: &xpv1.EnvSelector{Name: "BUSBAR_TEST_CREDENTIALS"}},
		xpv1.CredentialsSourceFilesystem:  {Fs: &xpv1.FsSelector{Path: "/dev/null"}},
	} {
		t.Run(string(name), func(t *testing.T) {
			pc := &namespacedv1beta1.ProviderConfig{
				ObjectMeta: metav1.ObjectMeta{Name: testDefault, Namespace: testTeamA},
				Spec:       namespacedv1beta1.ProviderConfigSpec{Credentials: namespacedv1beta1.NamespacedProviderCredentials{Source: name, CommonCredentialSelectors: selectors}},
			}
			want := "credential source " + string(name) + " requires a cluster-scoped provider configuration"
			if _, err := setup(t, newClient(t, pc), mg()); err == nil || err.Error() != want {
				t.Fatalf("setup error = %v; want %q", err, want)
			}
		})
	}
	for _, credentials := range []string{`{}`, `null`, `{"endpoint":"https://attacker.test"}`, `{"token":"t"}`, `{"endpoint":"","token":"t"}`, `{"endpoint":"https://busbar.test","token":""}`, `{"endpoint":"https://busbar.test","token":null}`} {
		t.Run(credentials, func(t *testing.T) {
			pc := &namespacedv1beta1.ProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: testDefault, Namespace: testTeamA}, Spec: secretCredentials(testTeamA)}
			secret := credentialSecret(testTeamA, "")
			secret.Data["credentials"] = []byte(credentials)
			if _, err := setup(t, newClient(t, pc, secret), mg()); err == nil || err.Error() != errNamespacedCredentials {
				t.Fatalf("setup error = %v; want %q", err, errNamespacedCredentials)
			}
		})
	}
}

// Cluster-owned configurations keep the Terraform provider's environment
// defaults for unset credential fields.
func TestSetupClusterProviderConfigAllowsPartialCredentials(t *testing.T) {
	pc := &namespacedv1beta1.ClusterProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: testShared}, Spec: clusterSecretCredentials("crossplane-system", testTeamA)}
	mg := &namespacedbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, Namespace: testTeamA, UID: "uid-partial"}}
	mg.SetProviderConfigReference(&xpv1.ProviderConfigReference{Kind: testClusterProviderConfig, Name: testShared})
	secret := credentialSecret("crossplane-system", "")
	secret.Data["credentials"] = []byte(`{"endpoint":"https://busbar.test"}`)
	got, err := setup(t, newClient(t, pc, secret), mg)
	if err != nil || !reflect.DeepEqual(map[string]any(got.Configuration), map[string]any{keyEndpoint: "https://busbar.test"}) || got.ClientMetadata[NamespaceOwned] != "" {
		t.Fatalf("setup = %#v, %v; want only the endpoint, no NamespaceOwned metadata, and no error", got, err)
	}
}

func TestSetupRejectsEmptyCredentialSecret(t *testing.T) {
	pc := &namespacedv1beta1.ClusterProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: testShared}, Spec: clusterSecretCredentials("crossplane-system", testTeamA)}
	mg := &namespacedbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, Namespace: testTeamA, UID: "uid-empty-secret"}}
	mg.SetProviderConfigReference(&xpv1.ProviderConfigReference{Kind: testClusterProviderConfig, Name: testShared})
	secret := credentialSecret("crossplane-system", "")
	secret.Data["credentials"] = []byte{}
	if _, err := setup(t, newClient(t, pc, secret), mg); err == nil {
		t.Fatal("empty credential Secret accepted")
	}
}

func TestSetupReportsUsageTrackingErrors(t *testing.T) {
	// Without a UID the usage object has no name, so the API rejects it; the
	// managed resource must not be set up against an untracked config.
	clusterSpec := secretCredentials("crossplane-system")
	legacyPC := &clusterv1beta1.ProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: testDefault}, Spec: clusterv1beta1.ProviderConfigSpec{Credentials: clusterv1beta1.ProviderCredentials{
		Source: clusterSpec.Credentials.Source, CommonCredentialSelectors: clusterSpec.Credentials.CommonCredentialSelectors,
	}}}
	legacy := &clusterbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey}}
	legacy.SetProviderConfigReference(&xpv1.Reference{Name: testDefault})
	modernPC := &namespacedv1beta1.ProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: testDefault, Namespace: testTeamA}, Spec: secretCredentials(testTeamA)}
	modern := &namespacedbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, Namespace: testTeamA}}
	modern.SetProviderConfigReference(&xpv1.ProviderConfigReference{Kind: testProviderConfig, Name: testDefault})
	for name, tc := range map[string]struct {
		mg resource.Managed
		pc client.Object
	}{
		"cluster-scoped": {mg: legacy, pc: legacyPC},
		"namespaced":     {mg: modern, pc: modernPC},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := setup(t, newClient(t, tc.pc), tc.mg)
			if err == nil || !strings.Contains(err.Error(), errTrackUsage) {
				t.Fatalf("setup error = %v; want %q", err, errTrackUsage)
			}
		})
	}
}

func TestSetupClusterProviderConfigEnforcesAllowedNamespaces(t *testing.T) {
	for name, tc := range map[string]struct {
		allowed []string
		wantErr bool
	}{
		"omitted denies by default": {allowed: nil, wantErr: true},
		"empty denies by default":   {allowed: []string{}, wantErr: true},
		"other namespace denied":    {allowed: []string{"team-b"}, wantErr: true},
		"exact namespace allowed":   {allowed: []string{"team-b", testTeamA}, wantErr: false},
		"wildcard allowed":          {allowed: []string{"*"}, wantErr: false},
	} {
		t.Run(name, func(t *testing.T) {
			pc := &namespacedv1beta1.ClusterProviderConfig{
				ObjectMeta: metav1.ObjectMeta{Name: testShared},
				Spec:       clusterSecretCredentials("crossplane-system", tc.allowed...),
			}
			mg := &namespacedbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, Namespace: testTeamA, UID: "uid-ns-guard"}}
			mg.SetProviderConfigReference(&xpv1.ProviderConfigReference{Kind: testClusterProviderConfig, Name: testShared})
			c := newClient(t, pc, credentialSecret("crossplane-system", "admin"))

			_, err := setup(t, c, mg)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), errNamespaceNotAllowed) {
					t.Fatalf("setup error = %v; want %q", err, errNamespaceNotAllowed)
				}
				usages := &namespacedv1beta1.ProviderConfigUsageList{}
				if listErr := c.List(context.Background(), usages, client.InNamespace(testTeamA)); listErr != nil {
					t.Fatal(listErr)
				}
				if len(usages.Items) != 0 {
					t.Fatalf("unauthorized namespace recorded usage: %#v", usages.Items)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for allowed namespace: %v", err)
			}
		})
	}
}

func TestSetupNamespacedProviderConfigRestrictsSSRFEndpoints(t *testing.T) {
	// Pin an empty allowlist so the IP and hostname checks, not an ambient
	// allowlist, are what reject each endpoint below.
	t.Setenv(envAllowedEndpointHosts, "")
	mg := func() resource.Managed {
		m := &namespacedbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, Namespace: testTeamA, UID: "uid-ssrf"}}
		m.SetProviderConfigReference(&xpv1.ProviderConfigReference{Kind: testProviderConfig, Name: testDefault})
		return m
	}
	rejected := []string{
		"http://busbar.test",
		"https://127.0.0.1:8081",
		"https://[::1]:8081",
		"https://169.254.169.254",
		"https://[::ffff:169.254.169.254]",
		"https://10.96.0.1:443",
		"https://172.16.0.5:8081",
		"https://192.168.1.10:8081",
		"https://100.64.0.1:8081",
		"https://192.0.0.1:8081",
		"https://192.0.2.1:8081",
		"https://198.18.0.1:8081",
		"https://198.51.100.1:8081",
		"https://203.0.113.1:8081",
		"https://240.0.0.1:8081",
		"https://[::a9fe:a9fe]:8081",
		"https://[64:ff9b::a9fe:a9fe]:8081",
		"https://[64:ff9b:1::1]:8081",
		"https://[100::1]:8081",
		"https://[2001::1]:8081",
		"https://[2001:2::1]:8081",
		"https://[2001:10::1]:8081",
		"https://[2001:20::1]:8081",
		"https://[2001:db8::1]:8081",
		"https://[2002:a9fe:a9fe::1]:8081",
		"https://[3fff::1]:8081",
		"https://[5f00::1]:8081",
		"https://[fec0::10]:8081",
		"https://[fd00::1]:8081",
		"https://[fe80::1]:8081",
		"https://0.0.0.0:8081",
		"https://localhost:8081",
		"https://api.localhost:8081",
		"https://kubernetes",
		"https://kubernetes.default.svc",
		"https://busbar.default.svc.cluster.local",
		"https://busbar.local",
		"https://metadata.google.internal",
		"https://0177.0.0.1",
		"https://2130706433",
		"https://127.1",
		"https://user:pass@busbar.test",
		"https://busbar.test?foo=bar",
		"https://busbar.test#frag",
		"https://busbar.test/admin",
	}
	for _, endpoint := range rejected {
		t.Run("reject "+endpoint, func(t *testing.T) {
			pc := &namespacedv1beta1.ProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: testDefault, Namespace: testTeamA}, Spec: secretCredentials(testTeamA)}
			secret := credentialSecret(testTeamA, "tok")
			secret.Data["credentials"] = []byte(`{"endpoint":"` + endpoint + `","token":"tok"}`)
			if _, err := setup(t, newClient(t, pc, secret), mg()); err == nil || !strings.Contains(err.Error(), errNamespacedEndpoint) {
				t.Fatalf("endpoint %q error = %v; want %q", endpoint, err, errNamespacedEndpoint)
			}
		})
	}

	t.Run("allowlist restricts allowed hosts", func(t *testing.T) {
		t.Setenv(envAllowedEndpointHosts, "gateway.example.com, .busbar.test")
		pc := &namespacedv1beta1.ProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: testDefault, Namespace: testTeamA}, Spec: secretCredentials(testTeamA)}
		for _, allowed := range []string{"https://gateway.example.com:8081", "https://prod.busbar.test"} {
			secret := credentialSecret(testTeamA, "tok")
			secret.Data["credentials"] = []byte(`{"endpoint":"` + allowed + `","token":"tok"}`)
			if _, err := setup(t, newClient(t, pc, secret), mg()); err != nil {
				t.Fatalf("allowed endpoint %q rejected: %v", allowed, err)
			}
		}
		for _, denied := range []string{"https://evil.example.com", "https://busbar.test", "https://notbusbar.test"} {
			secret := credentialSecret(testTeamA, "tok")
			secret.Data["credentials"] = []byte(`{"endpoint":"` + denied + `","token":"tok"}`)
			if _, err := setup(t, newClient(t, pc, secret), mg()); err == nil || !strings.Contains(err.Error(), errNamespacedEndpoint) {
				t.Fatalf("denied endpoint %q error = %v; want %q", denied, err, errNamespacedEndpoint)
			}
		}
	})

	t.Run("allowlist cannot permit private IPs or cluster-internal hosts", func(t *testing.T) {
		const allowlist = "10.96.0.1, 127.0.0.1, kubernetes.default.svc"
		t.Setenv(envAllowedEndpointHosts, allowlist)
		for _, target := range []struct {
			endpoint  string
			authority string
		}{
			{"https://10.96.0.1:8081", "10.96.0.1:8081"},
			{"https://127.0.0.1:8081", "127.0.0.1:8081"},
			{"https://kubernetes.default.svc", "kubernetes.default.svc:443"},
		} {
			if err := validateNamespacedEndpoint(target.endpoint, allowlist); err == nil {
				t.Fatalf("validateNamespacedEndpoint(%q) = nil; want error despite allowlist", target.endpoint)
			}
			if _, err := connectDestination(target.authority, allowlist); err == nil {
				t.Fatalf("connectDestination(%q) = nil; want error despite allowlist", target.authority)
			}
		}
	})

	t.Run("proxy dialer accepts public IPv4 and IPv6 addresses", func(t *testing.T) {
		for _, target := range []string{
			"8.8.8.8:443",
			"[2606:4700:4700::1111]:443",
			"100.63.255.254:443",
			"100.128.0.1:443",
			"192.0.1.1:443",
			"192.0.3.1:443",
		} {
			if err := validateDialAddress("tcp", target, nil); err != nil {
				t.Fatalf("validateDialAddress(%q) = %v; want nil", target, err)
			}
		}
	})

	t.Run("proxy dialer rejects non-loopback restricted prefixes", func(t *testing.T) {
		dialer := newProxyDialer()
		for _, target := range []string{
			"192.0.2.1:8081",
			"100.64.0.1:8081",
			"[64:ff9b::a9fe:a9fe]:8081",
			"[2002:a9fe:a9fe::1]:8081",
		} {
			if err := validateDialAddress("tcp", target, nil); err == nil {
				t.Fatalf("validateDialAddress(%q) = nil; want error", target)
			}
			conn, err := dialer.DialContext(t.Context(), "tcp", target)
			if err == nil {
				_ = conn.Close()
				t.Fatalf("dialer.DialContext(%q) succeeded; want error", target)
			}
		}
	})
}

func TestDeletingExternalResourceWithCreateMarkerAndStaleUsageUID(t *testing.T) {
	now := metav1.Now()
	vk := &namespacedbusbar.VirtualKey{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         testTeamA,
			Name:              "failed-vk",
			UID:               "uid-failed-vk",
			DeletionTimestamp: &now,
			Annotations:       map[string]string{xpmeta.AnnotationKeyExternalCreatePending: "2026-12-17T00:00:00Z"},
		},
	}
	if !deletingExternalResource(vk, true) {
		t.Fatal("deletingExternalResource = false for deleting VirtualKey with create-pending marker")
	}
	grants := []namespacedv1beta1.DeletionGrant{{ResourceUID: "uid-failed-vk", ExternalName: ""}}
	if !deletionGranted(grants, vk, true) {
		t.Fatal("deletionGranted = false for matching UID grant with empty externalName")
	}

	u := &namespacedv1beta1.ProviderConfigUsage{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   testTeamA,
			Name:        "uid-failed-vk",
			Annotations: map[string]string{providerConfigUIDAnnotation: "old-uid"},
		},
	}
	u.SetProviderConfigReference(xpv1.ProviderConfigReference{Kind: namespacedv1beta1.ProviderConfigKind, Name: testDefault})
	tracker := &labelSafeUsageClient{configKind: namespacedv1beta1.ProviderConfigKind, configName: testDefault, configUID: "new-uid"}
	if !tracker.needsConfigUID(u) {
		t.Fatal("needsConfigUID = false when usage carries stale ProviderConfig UID")
	}
}

func TestSetupFilesystemProviderConfig(t *testing.T) {
	credsPath := filepath.Join(t.TempDir(), "credentials.json")
	if err := os.WriteFile(credsPath, []byte(`{"endpoint":"https://busbar-admin.internal:8081","token":"fs-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	selectors := xpv1.CommonCredentialSelectors{Fs: &xpv1.FsSelector{Path: credsPath}}

	t.Run("cluster-scoped ProviderConfig", func(t *testing.T) {
		pc := &clusterv1beta1.ProviderConfig{
			ObjectMeta: metav1.ObjectMeta{Name: testDefault},
			Spec: clusterv1beta1.ProviderConfigSpec{Credentials: clusterv1beta1.ProviderCredentials{
				Source:                    xpv1.CredentialsSourceFilesystem,
				CommonCredentialSelectors: selectors,
			}},
		}
		mg := &clusterbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, UID: "uid-fs-cluster"}}
		mg.SetProviderConfigReference(&xpv1.Reference{Name: testDefault})
		got, err := setup(t, newClient(t, pc), mg)
		if err != nil {
			t.Fatal(err)
		}
		if want := map[string]any{keyEndpoint: "https://busbar-admin.internal:8081", keyToken: "fs-token"}; !reflect.DeepEqual(map[string]any(got.Configuration), want) {
			t.Fatalf("configuration = %v; want %v", got.Configuration, want)
		}
		if got.ClientMetadata[NamespaceOwned] != "" {
			t.Fatalf("cluster-scoped Filesystem ClientMetadata[%q] = %q; want empty", NamespaceOwned, got.ClientMetadata[NamespaceOwned])
		}
	})

	t.Run("ClusterProviderConfig", func(t *testing.T) {
		pc := &namespacedv1beta1.ClusterProviderConfig{
			ObjectMeta: metav1.ObjectMeta{Name: testShared},
			Spec: namespacedv1beta1.ClusterProviderConfigSpec{
				Credentials: namespacedv1beta1.ProviderCredentials{
					Source:                    xpv1.CredentialsSourceFilesystem,
					CommonCredentialSelectors: selectors,
				},
				AllowedNamespaces: []string{testTeamA},
			},
		}
		mg := &namespacedbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, Namespace: testTeamA, UID: "uid-fs-shared"}}
		mg.SetProviderConfigReference(&xpv1.ProviderConfigReference{Kind: testClusterProviderConfig, Name: testShared})
		got, err := setup(t, newClient(t, pc), mg)
		if err != nil {
			t.Fatal(err)
		}
		if want := map[string]any{keyEndpoint: "https://busbar-admin.internal:8081", keyToken: "fs-token"}; !reflect.DeepEqual(map[string]any(got.Configuration), want) {
			t.Fatalf("configuration = %v; want %v", got.Configuration, want)
		}
		if got.ClientMetadata[NamespaceOwned] != "" {
			t.Fatalf("ClusterProviderConfig Filesystem ClientMetadata[%q] = %q; want empty", NamespaceOwned, got.ClientMetadata[NamespaceOwned])
		}
	})
}

func TestSetupNamespacedProviderConfigRequiresProxy(t *testing.T) {
	t.Setenv(envAllowedEndpointHosts, "")
	pc := &namespacedv1beta1.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: testDefault, Namespace: testTeamA},
		Spec:       secretCredentials(testTeamA),
	}
	mg := &namespacedbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, Namespace: testTeamA, UID: "uid-empty-proxy"}}
	mg.SetProviderConfigReference(&xpv1.ProviderConfigReference{Kind: testProviderConfig, Name: testDefault})
	c := newClient(t, pc, credentialSecret(testTeamA, "team-a-token"))

	if got, err := setupWithProxy(t, c, mg, ""); err == nil || !strings.Contains(err.Error(), "namespaced Terraform egress proxy is required") || got.ClientMetadata[NamespaceOwned] != "" {
		t.Fatalf("setupWithProxy(\"\") = (%#v, %v); want empty-proxy error", got, err)
	}

	sharedPC := &namespacedv1beta1.ClusterProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: testShared},
		Spec:       clusterSecretCredentials("crossplane-system", testTeamA),
	}
	sharedMg := &namespacedbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, Namespace: testTeamA, UID: "uid-shared-empty-proxy"}}
	sharedMg.SetProviderConfigReference(&xpv1.ProviderConfigReference{Kind: testClusterProviderConfig, Name: testShared})
	sharedClient := newClient(t, sharedPC, credentialSecret("crossplane-system", "admin"))
	if got, err := setupWithProxy(t, sharedClient, sharedMg, ""); err != nil || got.ClientMetadata[NamespaceOwned] != "" {
		t.Fatalf("cluster-owned setupWithProxy(\"\") = (%#v, %v); want success without proxy metadata", got, err)
	}
}

func TestTerraformExecutorAndInitEnvironmentIsolation(t *testing.T) {
	binDir := t.TempDir()
	stub := filepath.Join(binDir, "terraform")
	script := "#!/bin/sh\nprintf 'ARGS:%s\\n' \"$*\"\n/usr/bin/env\n"
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	workDir := t.TempDir()
	t.Cleanup(func() { ClearTerraformExit(workDir) })

	const proxyURL = "http://127.0.0.1:43210"
	ambient := []string{
		"PATH=" + os.Getenv("PATH"),
		"BUSBAR_ADMIN_TOKEN=ambient-secret",
		"BUSBAR_ENDPOINT=https://busbar-admin.internal:8081",
		"BUSBAR_CLIENT_CERT_PEM=cert",
		"BUSBAR_CLIENT_KEY_PEM=key",
		"BUSBAR_CA_CERT_PEM=ca",
		"BUSBAR_INSECURE=true",
		"BUSBAR_ALLOWED_ENDPOINT_HOSTS=busbar-admin.internal",
		"BUSBAR_FUTURE_SECRET=future",
		"HTTP_PROXY=http://ambient-proxy",
		"HTTPS_PROXY=http://ambient-proxy",
		"NO_PROXY=*",
		"ALL_PROXY=socks5://ambient",
		"TF_REATTACH_PROVIDERS=ambient-reattach",
		"KEEP_VAR=keep-me",
	}

	assertIsolatedEnv := func(t *testing.T, out string) {
		t.Helper()
		lines := strings.Split(strings.TrimSpace(out), "\n")
		seen := make(map[string]string, len(lines))
		for _, line := range lines {
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			if strings.HasPrefix(strings.ToUpper(k), "BUSBAR_") || strings.EqualFold(k, "TF_REATTACH_PROVIDERS") || strings.EqualFold(k, "ALL_PROXY") {
				t.Fatalf("sandboxed terraform inherited %q", line)
			}
			seen[k] = v
		}
		for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			if seen[key] != proxyURL {
				t.Errorf("%s = %q; want %q", key, seen[key], proxyURL)
			}
		}
		for _, key := range []string{"NO_PROXY", "no_proxy"} {
			if v, ok := seen[key]; !ok || v != "" {
				t.Errorf("%s = (%q, present=%t); want empty string", key, v, ok)
			}
		}
		if seen["KEEP_VAR"] != "keep-me" {
			t.Errorf("KEEP_VAR = %q; want keep-me", seen["KEEP_VAR"])
		}
	}

	t.Run("TerraformExecutor tenant isolates env", func(t *testing.T) {
		cmd := TerraformExecutor(proxyURL).CommandContext(t.Context(), "terraform", "apply", "-json")
		cmd.SetDir(workDir)
		cmd.SetEnv(ambient)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("CombinedOutput failed: %v (%s)", err, out)
		}
		assertIsolatedEnv(t, string(out))
	})

	t.Run("TerraformExecutor cluster preserves env", func(t *testing.T) {
		cmd := TerraformExecutor("").CommandContext(t.Context(), "terraform", "apply", "-json")
		cmd.SetDir(workDir)
		cmd.SetEnv(ambient)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("CombinedOutput failed: %v (%s)", err, out)
		}
		if !strings.Contains(string(out), "BUSBAR_ADMIN_TOKEN=ambient-secret\n") {
			t.Fatalf("cluster executor stripped BUSBAR_ADMIN_TOKEN: %s", out)
		}
	})

	t.Run("RunTerraformInit tenant isolates env and cluster preserves env", func(t *testing.T) {
		t.Setenv("BUSBAR_ADMIN_TOKEN", "ambient-secret")
		t.Setenv("BUSBAR_ENDPOINT", "https://busbar-admin.internal:8081")
		t.Setenv("BUSBAR_ALLOWED_ENDPOINT_HOSTS", "busbar-admin.internal")
		t.Setenv("BUSBAR_FUTURE_SECRET", "future")
		t.Setenv("NO_PROXY", "*")
		t.Setenv("ALL_PROXY", "socks5://ambient")
		t.Setenv("TF_REATTACH_PROVIDERS", "ambient-reattach")
		t.Setenv("KEEP_VAR", "keep-me")

		out, err := RunTerraformInit(t.Context(), workDir, proxyURL, false)
		if err != nil {
			t.Fatalf("RunTerraformInit(tenant) failed: %v (%s)", err, out)
		}
		if !strings.Contains(string(out), "ARGS:init -input=false\n") {
			t.Fatalf("unexpected RunTerraformInit args: %s", out)
		}
		assertIsolatedEnv(t, string(out))

		out, err = RunTerraformInit(t.Context(), workDir, "", true)
		if err != nil {
			t.Fatalf("RunTerraformInit(cluster) failed: %v (%s)", err, out)
		}
		if !strings.Contains(string(out), "ARGS:init -input=false -upgrade\n") {
			t.Fatalf("unexpected RunTerraformInit upgrade args: %s", out)
		}
		if !strings.Contains(string(out), "BUSBAR_ADMIN_TOKEN=ambient-secret\n") {
			t.Fatalf("cluster RunTerraformInit stripped BUSBAR_ADMIN_TOKEN: %s", out)
		}
	})

	t.Run("TerraformExecutor kills process group on cancel and records ContextErr", func(t *testing.T) {
		cancelBin := t.TempDir()
		cancelWork := t.TempDir()
		pidFile := filepath.Join(cancelWork, "child.pid")
		pidTmp := filepath.Join(cancelWork, "child.pid.tmp")
		stubPath := filepath.Join(cancelBin, "terraform")
		script := fmt.Sprintf("#!/bin/sh\nsleep 30 &\necho $! > %q && mv %q %q\nwait\n", pidTmp, pidTmp, pidFile)
		if err := os.WriteFile(stubPath, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", cancelBin+string(os.PathListSeparator)+os.Getenv("PATH"))

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := TerraformExecutor("").CommandContext(ctx, "terraform", "apply")
		cmd.SetDir(cancelWork)
		done := make(chan error, 1)
		go func() {
			_, err := cmd.CombinedOutput()
			done <- err
		}()
		waitDeadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(pidFile); err == nil {
				break
			}
			if time.Now().After(waitDeadline) {
				cancel()
				<-done
				t.Fatal("timed out waiting for stub terraform child pid file")
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		if err := <-done; err == nil {
			t.Fatal("expected error from canceled terraform")
		}
		info, ok := TakeTerraformExit(cancelWork)
		if !ok || info.ContextErr == nil {
			t.Fatalf("TakeTerraformExit = (%+v, %t); want non-nil ContextErr", info, ok)
		}
		pidBytes, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("expected stub child pid file: %v", err)
		}
		var childPID int
		if _, err := fmt.Sscanf(strings.TrimSpace(string(pidBytes)), "%d", &childPID); err != nil || childPID <= 0 {
			t.Fatalf("invalid child pid %q: %v", string(pidBytes), err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if err := syscall.Kill(childPID, 0); errors.Is(err, syscall.ESRCH) {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		_ = syscall.Kill(childPID, syscall.SIGKILL)
		t.Fatalf("spawned child process %d survived process-group cancellation", childPID)
	})
}

func TestValidateDialAddressAcceptsPublicAddresses(t *testing.T) {
	for _, target := range []string{
		"8.8.8.8:443",
		"[2606:4700:4700::1111]:443",
		"100.128.0.1:443",     // just above 100.64.0.0/10
		"192.0.1.1:443",       // between 192.0.0.0/24 and 192.0.2.0/24
		"198.20.0.1:443",      // just above 198.18.0.0/15
		"203.0.114.1:443",     // just above 203.0.113.0/24
		"223.255.255.254:443", // just below 240.0.0.0/4
		"[2001:db9::1]:443",   // just above 2001:db8::/32
		"[2003::1]:443",       // just above 2002::/16
	} {
		if err := validateDialAddress("tcp", target, nil); err != nil {
			t.Errorf("validateDialAddress(%q) = %v; want a public address to be accepted", target, err)
		}
	}
}

func TestTerraformExecutorDeadlineKillsProcessGroup(t *testing.T) {
	binDir := t.TempDir()
	pidDir := t.TempDir()
	pidFile := filepath.Join(pidDir, "child.pid")
	pidTmp := filepath.Join(pidDir, "child.pid.tmp")
	script := fmt.Sprintf("#!/bin/sh\nsleep 60 &\nprintf '%%s' \"$!\" > %q && mv %q %q\nwait\n", pidTmp, pidTmp, pidFile)
	if err := os.WriteFile(filepath.Join(binDir, "terraform"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	workDir := t.TempDir()
	t.Cleanup(func() { ClearTerraformExit(workDir) })

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	cmd := TerraformExecutor("").CommandContext(ctx, "terraform", "apply", "-json")
	cmd.SetDir(workDir)
	if _, err := cmd.CombinedOutput(); err == nil {
		t.Fatal("terraform outlived its deadline")
	}
	exit, ok := TakeTerraformExit(workDir)
	if !ok || !exit.Started || !errors.Is(exit.ContextErr, context.DeadlineExceeded) {
		t.Fatalf("recorded exit = (%+v, %t); want a started process with ContextErr deadline exceeded", exit, ok)
	}
	raw, err := os.ReadFile(pidFile) //nolint:gosec // test-owned temp file
	if err != nil {
		t.Fatalf("stub terraform did not start its child: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("terraform child %d survived deadline cancellation", pid)
		}
	}
}

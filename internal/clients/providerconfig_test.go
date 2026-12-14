package clients

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"golang.org/x/sys/unix"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	clusterbusbar "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/busbar/v1alpha1"
	clusterv1beta1 "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/v1beta1"
	namespacedbusbar "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/busbar/v1alpha1"
	namespacedv1beta1 "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/v1beta1"
)

func TestClusterProviderConfigDrainRequiresExactDeletingIdentity(t *testing.T) {
	pc := &namespacedv1beta1.ClusterProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: testShared},
		Spec:       clusterSecretCredentials("crossplane-system"),
	}
	pc.Spec.DeletionGrants = []namespacedv1beta1.DeletionGrant{{ResourceUID: "fixture-uid", ExternalName: "vk_recorded"}}
	obj := &namespacedbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, Namespace: testTeamA, UID: "fixture-uid"}}
	obj.SetProviderConfigReference(&xpv1.ProviderConfigReference{Kind: testClusterProviderConfig, Name: testShared})
	obj.SetManagementPolicies(xpv1.ManagementPolicies{xpv1.ManagementActionAll})
	meta.SetExternalName(obj, "vk_recorded")
	c := newClient(t, pc, credentialSecret("crossplane-system", "admin"))
	if _, err := setup(t, c, obj); err == nil {
		t.Fatal("deletion grant allowed normal reconciliation")
	}
	now := metav1.Now()
	obj.SetDeletionTimestamp(&now)
	if _, err := setup(t, c, obj); err != nil {
		t.Fatal(err)
	}
	meta.SetExternalName(obj, "vk_different")
	if _, err := setup(t, c, obj); err == nil {
		t.Fatal("deletion grant allowed an external identity it does not name")
	}
}

func TestChangingProviderConfigReferenceClearsOldUsage(t *testing.T) {
	t.Setenv(envAllowedEndpointHosts, "")
	pc := &namespacedv1beta1.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: testDefault, Namespace: testTeamA},
		Spec:       secretCredentials(testTeamA),
	}
	target := &namespacedv1beta1.ClusterProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: testShared}}
	for _, ref := range []xpv1.ProviderConfigReference{
		{Kind: testProviderConfig, Name: "missing"},
		{Kind: testClusterProviderConfig, Name: testShared},
		{Kind: "ProviderConfgi", Name: testDefault},
	} {
		t.Run(ref.Name, func(t *testing.T) {
			c := newClient(t, pc.DeepCopy(), target.DeepCopy(), credentialSecret(testTeamA, "operator"))
			obj := &namespacedbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, Namespace: testTeamA, UID: "fixture-uid"}}
			obj.SetProviderConfigReference(&xpv1.ProviderConfigReference{Kind: testProviderConfig, Name: testDefault})
			if _, err := setup(t, c, obj); err != nil {
				t.Fatal(err)
			}
			obj.SetProviderConfigReference(&ref)
			if _, err := setup(t, c, obj); err == nil {
				t.Fatal("invalid provider config reference accepted")
			}
			usages := &namespacedv1beta1.ProviderConfigUsageList{}
			if err := c.List(context.Background(), usages); err != nil || len(usages.Items) != 0 {
				t.Fatalf("invalid target retained old usage: %#v (%v)", usages.Items, err)
			}
		})
	}
}

func TestProviderConfigRevalidatesUIDAfterTrackingUsage(t *testing.T) {
	pc := &namespacedv1beta1.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: testDefault, Namespace: testTeamA, UID: "original-config"},
		Spec:       secretCredentials(testTeamA),
	}
	c := newClient(t, pc, credentialSecret(testTeamA, "operator"))
	obj := &namespacedbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, Namespace: testTeamA, UID: "fixture-uid"}}
	obj.SetProviderConfigReference(&xpv1.ProviderConfigReference{Kind: testProviderConfig, Name: testDefault})
	reader := &changedConfigReader{Reader: c}
	fn := TerraformSetupBuilder("1.5.7", "getbusbar/busbar", "0.1.0", reader, "http://127.0.0.1:1", true)
	if _, err := fn(context.Background(), c, obj); err == nil || !strings.Contains(err.Error(), "was replaced") {
		t.Fatalf("setup with replaced config: %v", err)
	}
}

type changedConfigReader struct {
	client.Reader
	reads int
}

func (r *changedConfigReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := r.Reader.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	r.reads++
	if r.reads == 2 {
		obj.SetUID(types.UID("replacement-config"))
	}
	return nil
}

func TestFilesystemCredentialsRejectSpecialAndOversizedFiles(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := readCredentialFile(ctx, fifo); err == nil {
		t.Fatal("filesystem credential reader accepted a FIFO")
	}
	file := filepath.Join(dir, "credentials")
	if err := os.WriteFile(file, make([]byte, maxCredentialBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readCredentialFile(ctx, file); err == nil {
		t.Fatal("filesystem credential reader accepted an oversized file")
	}
	if err := os.WriteFile(file, []byte(`{"token":"fixture"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := readCredentialFile(ctx, file); err != nil || string(got) != `{"token":"fixture"}` {
		t.Fatalf("valid credentials read = %q, %v", got, err)
	}
}

func TestLongProviderConfigNamesTrackAndClearUsage(t *testing.T) {
	name := strings.Repeat("a", 32) + "." + strings.Repeat("b", 32)
	assertLabel := func(t *testing.T, usage, owner client.Object, kind string) {
		t.Helper()
		label := usage.GetLabels()[xpv1.LabelKeyProviderName]
		if label == "" || label == name || len(validation.IsValidLabelValue(label)) != 0 || !metav1.IsControlledBy(usage, owner) {
			t.Fatalf("usage has invalid label or controller: %#v", usage)
		}
		hash := usage.GetLabels()[ProviderConfigHashLabel]
		if len(hash) != 32 || len(validation.IsValidLabelValue(hash)) != 0 || hash != ProviderConfigHash(kind, name) {
			t.Fatalf("usage has invalid identity hash: %q", hash)
		}
	}
	t.Run("legacy", func(t *testing.T) {
		ctx := t.Context()
		pc := &clusterv1beta1.ProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: name}}
		short := &clusterv1beta1.ProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: testDefault}}
		c := newClient(t, pc, short)
		mg := &clusterbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, UID: "legacy-user"}}
		mg.SetProviderConfigReference(&xpv1.Reference{Name: testDefault})
		if _, err := resolveLegacy(ctx, c, c, mg, true); err != nil {
			t.Fatal(err)
		}
		usage := &clusterv1beta1.ProviderConfigUsage{}
		key := client.ObjectKey{Name: string(mg.GetUID())}
		if err := c.Get(ctx, key, usage); err != nil || usage.Labels[xpv1.LabelKeyProviderName] != testDefault {
			t.Fatalf("ordinary usage label = %q (%v)", usage.Labels[xpv1.LabelKeyProviderName], err)
		}
		mg.SetProviderConfigReference(&xpv1.Reference{Name: name})
		if _, err := resolveLegacy(ctx, c, c, mg, true); err != nil {
			t.Fatal(err)
		}
		if err := c.Get(ctx, key, usage); err != nil || usage.GetProviderConfigReference().Name != name {
			t.Fatalf("legacy usage = %#v (%v)", usage, err)
		}
		assertLabel(t, usage, mg, testProviderConfig)
		delete(usage.Labels, ProviderConfigHashLabel)
		if err := c.Update(ctx, usage); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveLegacy(ctx, c, c, mg, true); err != nil {
			t.Fatal(err)
		}
		if err := c.Get(ctx, key, usage); err != nil {
			t.Fatal(err)
		}
		assertLabel(t, usage, mg, testProviderConfig)
		mg.SetProviderConfigReference(&xpv1.Reference{Name: "missing"})
		if _, err := resolveLegacy(ctx, c, c, mg, true); err == nil {
			t.Fatal("missing config accepted")
		}
		if err := c.Get(ctx, key, usage); !apierrors.IsNotFound(err) {
			t.Fatalf("stale legacy usage remains: %v", err)
		}
	})
	for _, tc := range []struct {
		kind string
		pc   client.Object
	}{
		{testProviderConfig, &namespacedv1beta1.ProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testTeamA}}},
		{testClusterProviderConfig, &namespacedv1beta1.ClusterProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: namespacedv1beta1.ClusterProviderConfigSpec{AllowedNamespaces: []string{testTeamA}}}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			ctx := t.Context()
			c := newClient(t, tc.pc)
			mg := &namespacedbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, Namespace: testTeamA, UID: "modern-user"}}
			ref := xpv1.ProviderConfigReference{Name: name, Kind: tc.kind}
			mg.SetProviderConfigReference(&ref)
			if _, _, err := resolveModern(ctx, c, c, mg, true); err != nil {
				t.Fatal(err)
			}
			usage := &namespacedv1beta1.ProviderConfigUsage{}
			key := client.ObjectKey{Namespace: mg.GetNamespace(), Name: string(mg.GetUID())}
			if err := c.Get(ctx, key, usage); err != nil || usage.GetProviderConfigReference() != ref {
				t.Fatalf("modern usage = %#v (%v)", usage, err)
			}
			assertLabel(t, usage, mg, tc.kind)
			mg.SetProviderConfigReference(&xpv1.ProviderConfigReference{Name: "missing", Kind: tc.kind})
			if _, _, err := resolveModern(ctx, c, c, mg, true); err == nil {
				t.Fatal("missing config accepted")
			}
			if err := c.Get(ctx, key, usage); !apierrors.IsNotFound(err) {
				t.Fatalf("stale modern usage remains: %v", err)
			}
		})
	}
}

func TestTerminatingLegacyProviderConfigDeletionPolicy(t *testing.T) {
	now := metav1.Now()
	pc := &clusterv1beta1.ProviderConfig{ObjectMeta: metav1.ObjectMeta{
		Name: testDefault, DeletionTimestamp: &now, Finalizers: []string{"fixture-finalizer"},
	}}
	for _, tc := range []struct {
		name     string
		policies xpv1.ManagementPolicies
		enabled  bool
		want     bool
	}{
		{"observe and delete", xpv1.ManagementPolicies{xpv1.ManagementActionObserve, xpv1.ManagementActionDelete}, true, true},
		{"default all policies defers to orphan", xpv1.ManagementPolicies{xpv1.ManagementActionAll}, true, false},
		{"observe only", xpv1.ManagementPolicies{xpv1.ManagementActionObserve}, true, false},
		{"feature disabled", xpv1.ManagementPolicies{xpv1.ManagementActionDelete}, false, false},
		{"empty policies", nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newClient(t, pc.DeepCopy())
			mg := &clusterbusbar.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testKey, UID: "deleting-user", DeletionTimestamp: &now}}
			mg.SetProviderConfigReference(&xpv1.Reference{Name: testDefault})
			mg.SetDeletionPolicy(xpv1.DeletionOrphan)
			mg.SetManagementPolicies(tc.policies)
			meta.SetExternalName(mg, "deleting-key")
			_, err := resolveLegacy(t.Context(), c, c, mg, tc.enabled)
			if tc.want && err != nil {
				t.Fatalf("terminating ProviderConfig refused authorized deletion: %v", err)
			}
			if !tc.want && (err == nil || !strings.Contains(err.Error(), "is terminating")) {
				t.Fatalf("terminating ProviderConfig should refuse credential resolution: %v", err)
			}
		})
	}
}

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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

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
	ctx := context.Background()
	pc := &namespacedv1beta1.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: testDefault, Namespace: testTeamA},
		Spec:       secretCredentials(testTeamA),
	}
	target := &namespacedv1beta1.ClusterProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: testShared}}
	for _, ref := range []xpv1.ProviderConfigReference{
		{Kind: testProviderConfig, Name: "missing"},
		{Kind: testClusterProviderConfig, Name: testShared},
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
			if err := c.List(ctx, usages); err != nil || len(usages.Items) != 0 {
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
	fn := TerraformSetupBuilder("1.5.7", "getbusbar/busbar", "0.1.0", reader, "http://127.0.0.1:1")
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

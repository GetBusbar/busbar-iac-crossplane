package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/feature"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	namespaced "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/busbar/v1alpha1"
	"github.com/GetBusbar/busbar-iac-crossplane/config"
	"github.com/GetBusbar/busbar-iac-crossplane/internal/clients"
)

const legacyCreateSucceeded = "2026-01-01T00:00:00Z"

// A legacy v0.1.x Hook whose metadata.name is not a Terraform identifier must
// be matched by its Kubernetes name, not by the workspace's Terraform label.
func TestLegacyNamespacedHookWithNonIdentifierNameKeepsReconciling(t *testing.T) {
	const legacyName = "audit.v1"
	for _, tc := range []struct {
		externalName string
		readyOnly    bool
	}{
		{legacyName, false},
		{testTeamNamespace + "-" + legacyName, false},
		{legacyName, true},
	} {
		hook := &namespaced.Hook{ObjectMeta: metav1.ObjectMeta{Name: legacyName, Namespace: testTeamNamespace, UID: uuid.NewUUID()}}
		meta.SetExternalName(hook, tc.externalName)
		if tc.readyOnly {
			hook.SetConditions(xpv1.Available())
		} else {
			meta.AddAnnotations(hook, map[string]string{meta.AnnotationKeyExternalCreateSucceeded: legacyCreateSucceeded})
		}
		store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
		t.Cleanup(func() { _ = store.Remove(hook) })
		cfg := config.GetProvider().Resources[hookKind]
		if _, err := store.prepare(t.Context(), nopSecretClient{}, hook, fixtureSetup(), cfg); err != nil {
			t.Fatalf("prepare for legacy hook %q (external-name %q, readyOnly=%t) failed: %v", legacyName, tc.externalName, tc.readyOnly, err)
		}
	}

	// A name owned by another namespace still requires explicit adoption.
	foreign := &namespaced.Hook{ObjectMeta: metav1.ObjectMeta{Name: legacyName, Namespace: "other", UID: uuid.NewUUID()}}
	meta.SetExternalName(foreign, testTeamNamespace+"."+legacyName)
	meta.AddAnnotations(foreign, map[string]string{meta.AnnotationKeyExternalCreateSucceeded: legacyCreateSucceeded})
	store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
	t.Cleanup(func() { _ = store.Remove(foreign) })
	cfg := config.GetProvider().Resources[hookKind]
	if _, err := store.prepare(t.Context(), nopSecretClient{}, foreign, fixtureSetup(), cfg); err == nil || !strings.Contains(err.Error(), "adopt-existing-hook") {
		t.Fatalf("prepare for foreign hook = %v, want adoption guard error", err)
	}
}

func TestNamespacedHookExternalNameRejectsOverlongName(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := namespaced.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).Build()
	const ns = "platform-observability"
	longest := strings.Repeat("a", maxHookNameLength-len(ns)-1)
	for _, tc := range []struct {
		name    string
		wantErr bool
	}{
		{longest, false},
		{longest + "a", true},
	} {
		hook := &namespaced.Hook{ObjectMeta: metav1.ObjectMeta{Name: tc.name, Namespace: ns, UID: uuid.NewUUID()}}
		if err := kube.Create(t.Context(), hook); err != nil {
			t.Fatal(err)
		}
		err := NewNamespacedHookExternalName(kube).Initialize(t.Context(), hook)
		if tc.wantErr {
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("at most %d", maxHookNameLength)) || meta.GetExternalName(hook) != "" {
				t.Fatalf("Initialize(%d-char name) = %v, external-name %q; want a length error and no external-name", len(tc.name), err, meta.GetExternalName(hook))
			}
			continue
		}
		if err != nil || meta.GetExternalName(hook) != ns+"."+tc.name {
			t.Fatalf("Initialize(%d-char name) = %v, external-name length %d; want %d", len(tc.name), err, len(meta.GetExternalName(hook)), maxHookNameLength)
		}
	}
}

func TestSensitiveDigestIsKeyedByAdminCredentials(t *testing.T) {
	t.Setenv("BUSBAR_ADMIN_TOKEN", "")
	t.Setenv("BUSBAR_CLIENT_KEY_PEM", "")
	const value = `{"api_key":"guessable"}`
	key := sensitiveDigestKey(fixtureSetup())
	unkeyed := sha256.Sum256([]byte(value))
	digest := sensitiveDigest(key, value)
	if digest == "" || digest == hex.EncodeToString(unkeyed[:]) {
		t.Fatal("applied-input digest must be keyed, not a plain SHA-256 that MR readers can test guesses against")
	}
	other := terraform.Setup{Configuration: terraform.ProviderConfiguration{credentialToken: "other-admin-token"}}
	if sensitiveDigest(sensitiveDigestKey(other), value) == digest {
		t.Fatal("different admin credentials produced the same digest")
	}
	if sensitiveDigestKey(terraform.Setup{}) != nil || sensitiveDigest(nil, value) != "" {
		t.Fatal("a digest was produced without secret key material")
	}

	// Cluster-owned configurations fall back to the environment token, but a
	// namespace-owned configuration never reads the provider environment.
	t.Setenv("BUSBAR_ADMIN_TOKEN", testAdminToken)
	if got := sensitiveDigestKey(terraform.Setup{}); !bytes.Equal(got, key) {
		t.Fatal("cluster-owned configuration did not key digests with the environment token")
	}
	tenant := terraform.Setup{ClientMetadata: map[string]string{clients.NamespaceOwned: "http://127.0.0.1:1"}}
	if sensitiveDigestKey(tenant) != nil {
		t.Fatal("namespace-owned configuration keyed digests with the provider environment")
	}
}

func TestVirtualKeyCreateDeadlineBlocksRetry(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, namespaced.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).Build()
	for _, tc := range []struct {
		name     string
		applyErr error
		blocked  bool
	}{
		{"deadline", fmt.Errorf("terraform apply: %w", context.DeadlineExceeded), true},
		{"rejected", errors.New("terraform apply: gateway rejected the request"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := &namespaced.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: "vk-" + tc.name, Namespace: testTeamANamespace, UID: uuid.NewUUID()}}
			key.SetWriteConnectionSecretToReference(&xpv1.LocalSecretReference{Name: "vk-" + tc.name + "-secret"})
			if err := kube.Create(t.Context(), key); err != nil {
				t.Fatal(err)
			}
			applies := 0
			external := &externalClient{kube: kube, managementPoliciesEnabled: true, ExternalClient: managed.ExternalClientFns{
				CreateFn: func(context.Context, xpresource.Managed) (managed.ExternalCreation, error) {
					applies++
					return managed.ExternalCreation{}, tc.applyErr
				},
			}}
			_, err := external.Create(t.Context(), key)
			if !errors.Is(err, tc.applyErr) || errors.Is(err, errCreateOutcomeUnknown) != tc.blocked {
				t.Fatalf("Create = %v; want the apply error, outcome unknown=%t", err, tc.blocked)
			}
			fresh := &namespaced.VirtualKey{}
			if err := kube.Get(t.Context(), client.ObjectKeyFromObject(key), fresh); err != nil {
				t.Fatal(err)
			}
			if marked := fresh.GetAnnotations()[createOutcomeUnknownAnnotation] != ""; marked != tc.blocked || (key.GetAnnotations()[createOutcomeUnknownAnnotation] != "") != tc.blocked {
				t.Fatalf("outcome-unknown annotation persisted=%t, want %t", marked, tc.blocked)
			}
			if !tc.blocked {
				return
			}
			// Crossplane marks the create failed, so Observe finds no key and Create runs again.
			if _, err := external.Create(t.Context(), fresh); !errors.Is(err, errCreateOutcomeUnknown) || applies != 1 {
				t.Fatalf("retried Create = %v after %d applies; want it blocked without another apply", err, applies)
			}
		})
	}
}

func TestRevokeUnpublishedKeyReportsGuardRestoreSeparately(t *testing.T) {
	obj := &namespaced.VirtualKey{ObjectMeta: metav1.ObjectMeta{Namespace: testTeamNamespace, Name: testAppName, UID: uuid.NewUUID()}}
	obj.SetWriteConnectionSecretToReference(&xpv1.LocalSecretReference{Name: "revoke-connection"})
	store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
	t.Cleanup(func() { _ = store.Remove(obj) })
	dir := prepareWorkspaceFixture(t, store, obj, nopSecretClient{})
	assertPreventDestroy(t, obj, true)
	if err := writeJSON(filepath.Join(dir, stateFilename), fixtureState(`{"id":"`+recordedID+`"}`)); err != nil {
		t.Fatal(err)
	}
	meta.SetExternalName(obj, recordedID)
	persistErr := errors.New("connection Secret write failed")
	revoked := false
	external := &externalClient{ExternalClient: managed.ExternalClientFns{
		DeleteFn: func(context.Context, xpresource.Managed) (managed.ExternalDelete, error) {
			revoked = true
			// Make restoring the guard fail: a file cannot replace a non-empty directory.
			path := filepath.Join(dir, mainFilename)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(path, "blocker"), 0o700); err != nil {
				t.Fatal(err)
			}
			return managed.ExternalDelete{}, nil
		},
	}}
	err := external.revokeUnpublishedKey(t.Context(), obj, persistErr)
	if !revoked || !errors.Is(err, persistErr) {
		t.Fatalf("revokeUnpublishedKey = %v (revoked=%t)", err, revoked)
	}
	if msg := err.Error(); !strings.Contains(msg, "newly minted key revoked") || !strings.Contains(msg, "restore workspace destroy guard") ||
		strings.Contains(msg, "revocation failed") || strings.Contains(msg, "manual cleanup") {
		t.Fatalf("revokeUnpublishedKey = %q; want a revoked key with a separate guard-restore failure", msg)
	}
}

func TestVirtualKeyCreateOutcomeUnknownPersistsAfterCallerCancel(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := namespaced.SchemeBuilder.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	key := &namespaced.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: "vk-sigterm", Namespace: testTeamANamespace, UID: uuid.NewUUID()}}
	key.SetWriteConnectionSecretToReference(&xpv1.LocalSecretReference{Name: "vk-sigterm-secret"})
	if err := kube.Create(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	external := &externalClient{kube: kube, managementPoliciesEnabled: true, ExternalClient: managed.ExternalClientFns{
		CreateFn: func(context.Context, xpresource.Managed) (managed.ExternalCreation, error) {
			cancel()
			return managed.ExternalCreation{}, fmt.Errorf("terraform apply: %w", context.DeadlineExceeded)
		},
	}}
	if _, err := external.Create(ctx, key); !errors.Is(err, errCreateOutcomeUnknown) {
		t.Fatalf("Create = %v; want errCreateOutcomeUnknown", err)
	}
	fresh := &namespaced.VirtualKey{}
	if err := kube.Get(t.Context(), client.ObjectKeyFromObject(key), fresh); err != nil {
		t.Fatal(err)
	}
	if fresh.GetAnnotations()[createOutcomeUnknownAnnotation] == "" {
		t.Fatalf("create-outcome-unknown annotation was not persisted after caller cancel")
	}
}

func TestVirtualKeyAmbiguousApplyDeletionGuardAndRecovery(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := namespaced.SchemeBuilder.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).Build()
	store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})

	key := &namespaced.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: "vk-pending", Namespace: testTeamANamespace, UID: uuid.NewUUID()}}
	key.SetWriteConnectionSecretToReference(&xpv1.LocalSecretReference{Name: "vk-pending-secret"})
	if err := kube.Create(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Remove(key) })
	dir := prepareWorkspaceFixture(t, store, key, nopSecretClient{})
	if err := writeJSON(filepath.Join(dir, stateFilename), fixtureState(`{"id":"terraform-mint-123"}`)); err != nil {
		t.Fatal(err)
	}
	external := &externalClient{kube: kube, store: store, managementPoliciesEnabled: true, ExternalClient: managed.ExternalClientFns{
		CreateFn: func(context.Context, xpresource.Managed) (managed.ExternalCreation, error) {
			return managed.ExternalCreation{}, errors.New("terraform apply failed after gateway 502")
		},
		ObserveFn: func(_ context.Context, mg xpresource.Managed) (managed.ExternalObservation, error) {
			meta.SetExternalName(mg, recordedID)
			return managed.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
		},
	}}
	// Pending mint identity in state must mark create-outcome-unknown even without deadline expiry.
	if _, err := external.Create(t.Context(), key); !errors.Is(err, errCreateOutcomeUnknown) {
		t.Fatalf("Create with pending mint state = %v; want errCreateOutcomeUnknown", err)
	}
	// Deleting with create-outcome-unknown and no state/external-name must refuse silent finalization.
	stuck := key.DeepCopy()
	stuck.UID = uuid.NewUUID()
	now := metav1.Now()
	stuck.SetDeletionTimestamp(&now)
	if _, err := external.Observe(t.Context(), stuck); !errors.Is(err, errCreateOutcomeUnknown) {
		t.Fatalf("Observe on deleting outcome-unknown key = %v; want errCreateOutcomeUnknown", err)
	}
	// Once refresh resolves the pending mint and sets external-name, Observe clears the marker.
	obs, err := external.Observe(t.Context(), key)
	if err != nil || !obs.ResourceExists {
		t.Fatalf("Observe recovery = (%+v, %v); want ResourceExists=true", obs, err)
	}
	fresh := &namespaced.VirtualKey{}
	if err := kube.Get(t.Context(), client.ObjectKeyFromObject(key), fresh); err != nil {
		t.Fatal(err)
	}
	if fresh.GetAnnotations()[createOutcomeUnknownAnnotation] != "" {
		t.Fatalf("create-outcome-unknown annotation not cleared after refresh resolution: %v", fresh.Annotations)
	}
}

func TestCleanupOrphanWorkspaceOnObserveFailure(t *testing.T) {
	store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
	hook := &namespaced.Hook{ObjectMeta: metav1.ObjectMeta{Namespace: testTeamNamespace, Name: "orphan-hook", UID: uuid.NewUUID()}}
	t.Cleanup(func() { _ = store.Remove(hook) })
	dir := prepareWorkspaceFixture(t, store, hook, nopSecretClient{})
	external := &externalClient{store: store, managementPoliciesEnabled: true, ExternalClient: managed.ExternalClientFns{
		ObserveFn: func(context.Context, xpresource.Managed) (managed.ExternalObservation, error) {
			return managed.ExternalObservation{}, errors.New("unauthorized")
		},
	}}
	if _, err := external.Observe(t.Context(), hook); err == nil {
		t.Fatal("expected Observe error")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("workspace %s leaked after unfinalized Observe failure: %v", dir, err)
	}
}

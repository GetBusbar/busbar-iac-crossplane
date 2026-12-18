package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	tfjson "github.com/crossplane/upjet/v2/pkg/resource/json"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cluster "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/busbar/v1alpha1"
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
	err := external.revokeUnpublishedKey(t.Context(), obj, "persist VirtualKey connection Secret", persistErr, nil, nil)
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
	t.Run("removes workspace for unfinalized Hook even with external name", func(t *testing.T) {
		store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
		hook := &namespaced.Hook{ObjectMeta: metav1.ObjectMeta{Namespace: testTeamNamespace, Name: "orphan-hook", UID: uuid.NewUUID()}}
		meta.SetExternalName(hook, "team.orphan-hook")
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
	})

	t.Run("keeps workspace when finalizer or create marker is present", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			prep func(*namespaced.Hook)
		}{
			{"finalizer", func(h *namespaced.Hook) { h.Finalizers = []string{"finalizer.managedresource.crossplane.io"} }},
			{"create marker", func(h *namespaced.Hook) {
				meta.AddAnnotations(h, map[string]string{meta.AnnotationKeyExternalCreatePending: "2026-12-17T00:00:00Z"})
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
				hook := &namespaced.Hook{ObjectMeta: metav1.ObjectMeta{Namespace: testTeamNamespace, Name: "kept-hook", UID: uuid.NewUUID()}}
				meta.SetExternalName(hook, "team.kept-hook")
				tc.prep(hook)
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
				if _, err := os.Stat(dir); err != nil {
					t.Fatalf("workspace %s removed despite %s: %v", dir, tc.name, err)
				}
			})
		}
	})
	for _, tc := range []struct {
		name        string
		finalizer   bool
		annotations map[string]string
		removed     bool
	}{
		{name: "initialized external name", removed: true},
		{name: "finalizer", finalizer: true},
		{name: "create pending", annotations: map[string]string{meta.AnnotationKeyExternalCreatePending: legacyCreateSucceeded}},
		{name: "create succeeded", annotations: map[string]string{meta.AnnotationKeyExternalCreateSucceeded: legacyCreateSucceeded}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
			hook := &namespaced.Hook{ObjectMeta: metav1.ObjectMeta{Namespace: testTeamNamespace, Name: "orphan-hook", UID: uuid.NewUUID()}}
			// The namespaced Hook initializer sets this before Connect.
			meta.SetExternalName(hook, testTeamNamespace+".orphan-hook")
			meta.AddAnnotations(hook, tc.annotations)
			if tc.finalizer {
				meta.AddFinalizer(hook, "finalizer.managedresource.crossplane.io")
			}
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
			_, err := os.Stat(dir)
			if removed := errors.Is(err, os.ErrNotExist); removed != tc.removed {
				t.Fatalf("workspace %s removed=%t, want %t (stat error %v)", dir, removed, tc.removed, err)
			}
		})
	}
}

func TestObserveOnlyMissingResourceRemovesOrphanWorkspace(t *testing.T) {
	store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
	key := &namespaced.VirtualKey{ObjectMeta: metav1.ObjectMeta{Namespace: testTeamNamespace, Name: "observe-only", UID: uuid.NewUUID()}}
	key.SetManagementPolicies(xpv1.ManagementPolicies{xpv1.ManagementActionObserve})
	t.Cleanup(func() { _ = store.Remove(key) })
	dir := prepareWorkspaceFixture(t, store, key, nopSecretClient{})
	external := &externalClient{store: store, managementPoliciesEnabled: true}
	obs, err := external.Observe(t.Context(), key)
	if err != nil || obs.ResourceExists {
		t.Fatalf("Observe = (%+v, %v); want a missing resource without error", obs, err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("workspace %s leaked for a missing observe-only resource: %v", dir, err)
	}
}

func TestVirtualKeyCreateRealExecutorAmbiguity(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, namespaced.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.GetProviderNamespaced().Resources[virtualKeyKind]
	setupFn := func(context.Context, client.Client, xpresource.Managed) (terraform.Setup, error) {
		return terraform.Setup{
			Version:     testTerraformVersion,
			Requirement: terraform.ProviderRequirement{Source: testProviderSource, Version: "0.1.0"},
			Configuration: terraform.ProviderConfiguration{
				"endpoint": "https://busbar.example.com",
				"token":    testAdminToken,
			},
			ClientMetadata: map[string]string{clients.NamespaceOwned: "http://127.0.0.1:1"},
		}, nil
	}

	for _, tc := range []struct {
		name        string
		applyScript string
		removeBin   bool
		ambiguous   bool
	}{
		{
			name:        "signal killed child",
			applyScript: "kill -KILL $$",
			ambiguous:   true,
		},
		{
			name:        "gateway 502 diagnostic",
			applyScript: `printf '%s\n' '{"@level":"error","diagnostic":{"severity":"error","summary":"gateway error","detail":"POST /api/v1/admin/keys returned 502 Bad Gateway"}}'; exit 1`,
			ambiguous:   true,
		},
		{
			name:        "non-json crash output",
			applyScript: `printf 'connection reset by peer\n'; exit 1`,
			ambiguous:   true,
		},
		{
			name:        "definite 4xx rejection",
			applyScript: `printf '%s\n' '{"@level":"error","diagnostic":{"severity":"error","summary":"busbar rejected request","detail":"POST /api/v1/admin/keys returned 400 Bad Request"}}'; exit 1`,
			ambiguous:   false,
		},
		{
			name:      "launch failure before start",
			removeBin: true,
			ambiguous: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binDir := t.TempDir()
			countFile := filepath.Join(t.TempDir(), "apply-calls")
			stub := filepath.Join(binDir, "terraform")
			script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"init\" ]; then\n  exit 0\nfi\nprintf 'x' >> %q\n%s\n", countFile, tc.applyScript)
			if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			kube := fake.NewClientBuilder().WithScheme(scheme).Build()
			keyName := "vk-" + strings.ReplaceAll(tc.name, " ", "-")
			key := &namespaced.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: keyName, Namespace: testTeamANamespace, UID: uuid.NewUUID()}}
			key.Spec.ForProvider.Name = &keyName
			key.SetWriteConnectionSecretToReference(&xpv1.LocalSecretReference{Name: keyName + "-secret"})
			if err := kube.Create(t.Context(), key); err != nil {
				t.Fatal(err)
			}

			store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
			t.Cleanup(func() { _ = store.Remove(key) })

			external, err := NewConnector(kube, store, setupFn, cfg).Connect(t.Context(), key)
			if err != nil {
				t.Fatalf("Connect failed: %v", err)
			}
			if tc.removeBin {
				if err := os.Remove(stub); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", binDir)
			}

			_, createErr := external.Create(t.Context(), key)
			if createErr == nil {
				t.Fatal("Create succeeded; want error")
			}
			if errors.Is(createErr, errCreateOutcomeUnknown) != tc.ambiguous {
				t.Fatalf("Create error = %v; want errCreateOutcomeUnknown=%t", createErr, tc.ambiguous)
			}

			fresh := &namespaced.VirtualKey{}
			if err := kube.Get(t.Context(), client.ObjectKeyFromObject(key), fresh); err != nil {
				t.Fatal(err)
			}
			marked := fresh.GetAnnotations()[createOutcomeUnknownAnnotation] != ""
			if marked != tc.ambiguous {
				t.Fatalf("create-outcome-unknown persisted=%t, want %t (annotations=%v)", marked, tc.ambiguous, fresh.GetAnnotations())
			}

			if !tc.ambiguous {
				return
			}
			if _, retryErr := external.Create(t.Context(), fresh); !errors.Is(retryErr, errCreateOutcomeUnknown) {
				t.Fatalf("retry Create = %v; want errCreateOutcomeUnknown", retryErr)
			}
			callsRaw, err := os.ReadFile(countFile)
			if err != nil || len(callsRaw) != 1 {
				t.Fatalf("terraform apply ran %d times (%v); want 1", len(callsRaw), err)
			}
		})
	}
}

func TestVirtualKeyPostPublishPersistExternalNameFailureClearsSecret(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, cluster.AddToScheme, namespaced.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	patchErr := errors.New("external-name annotation patch rejected")
	revokeErr := errors.New("gateway revoke failed")

	for _, tc := range []struct {
		name        string
		deleteErr   error
		wantCleared bool
		wantSubstr  string
	}{
		{
			name:        "revoked clears published secret",
			deleteErr:   nil,
			wantCleared: true,
			wantSubstr:  "newly minted key revoked",
		},
		{
			name:        "revocation failure preserves secret and names stage",
			deleteErr:   revokeErr,
			wantCleared: false,
			wantSubstr:  "revocation failed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := &namespaced.VirtualKey{ObjectMeta: metav1.ObjectMeta{Namespace: testTeamNamespace, Name: testAppName, UID: uuid.NewUUID()}}
			obj.SetWriteConnectionSecretToReference(&xpv1.LocalSecretReference{Name: "post-publish-secret"})

			kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, target client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, isVK := target.(*namespaced.VirtualKey); isVK {
						return patchErr
					}
					return c.Patch(ctx, target, patch, opts...)
				},
			}).Build()

			store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
			t.Cleanup(func() { _ = store.Remove(obj) })
			dir := prepareWorkspaceFixture(t, store, obj, nopSecretClient{})

			external := &externalClient{kube: kube, store: store, managementPoliciesEnabled: true, ExternalClient: managed.ExternalClientFns{
				CreateFn: func(_ context.Context, mg xpresource.Managed) (managed.ExternalCreation, error) {
					if err := writeJSON(filepath.Join(dir, stateFilename), fixtureState(`{"id":"`+recordedID+`"}`)); err != nil {
						t.Fatal(err)
					}
					meta.SetExternalName(mg, recordedID)
					return managed.ExternalCreation{ConnectionDetails: managed.ConnectionDetails{testCredential: []byte(testMinted)}}, nil
				},
				DeleteFn: func(context.Context, xpresource.Managed) (managed.ExternalDelete, error) {
					return managed.ExternalDelete{}, tc.deleteErr
				},
			}}

			_, err := external.Create(t.Context(), obj)
			if !errors.Is(err, patchErr) {
				t.Fatalf("Create error = %v; want %v", err, patchErr)
			}
			msg := err.Error()
			if !strings.HasPrefix(msg, "persist VirtualKey external-name:") || !strings.Contains(msg, tc.wantSubstr) {
				t.Fatalf("Create error = %q; want prefix 'persist VirtualKey external-name:' and %q", msg, tc.wantSubstr)
			}
			if strings.Contains(msg, "persist VirtualKey connection Secret") {
				t.Fatalf("Create error %q wrongly blamed Secret publication", msg)
			}

			secret := &corev1.Secret{}
			key := client.ObjectKey{Namespace: testTeamNamespace, Name: "post-publish-secret"}
			if err := kube.Get(t.Context(), key, secret); err != nil {
				t.Fatalf("get connection Secret: %v", err)
			}
			if cleared := len(secret.Data) == 0; cleared != tc.wantCleared {
				t.Fatalf("Secret data cleared=%t (len=%d), want %t", cleared, len(secret.Data), tc.wantCleared)
			}
		})
	}
}

func TestIsDefinite4xxRejectionTable(t *testing.T) {
	for _, tc := range []struct {
		msg  string
		want bool
	}{
		{"POST /api/v1/admin/keys returned 400 Bad Request", true},
		{"status code: 401 unauthorized", true},
		{"HTTP/1.1 403 Forbidden", true},
		{"busbar rejected key: 409 Conflict", true},
		{"error 422 Unprocessable Entity", true},
		{"response: 429 Too Many Requests", true},
		{"POST /api/v1/admin/keys returned 408 Request Timeout", false},
		{"status 499 Client Closed Request", false},
		{"POST /api/v1/admin/keys returned 500 Internal Server Error", false},
		{"POST /api/v1/admin/keys returned 502 Bad Gateway", false},
		{"dial tcp 10.4.0.4:4000: i/o timeout after 400ms", false},
	} {
		if got := isDefinite4xxRejection(errors.New(tc.msg)); got != tc.want {
			t.Errorf("isDefinite4xxRejection(%q) = %t; want %t", tc.msg, got, tc.want)
		}
	}
}

func TestIsDefinite4xxRejection(t *testing.T) {
	for _, tc := range []struct {
		detail   string
		definite bool
	}{
		{"POST /api/v1/admin/keys returned 400 Bad Request", true},
		{"POST /api/v1/admin/keys returned 401 Unauthorized", true},
		{"POST /api/v1/admin/keys returned 403 Forbidden", true},
		{"POST /api/v1/admin/keys returned 409 Conflict", true},
		{"POST /api/v1/admin/keys returned 422 Unprocessable Entity", true},
		{"POST /api/v1/admin/keys returned 429 Too Many Requests", true},
		{"POST /api/v1/admin/keys returned 408 Request Timeout", false},
		{"POST /api/v1/admin/keys returned 499 Client Closed Request", false},
		{"POST /api/v1/admin/keys returned 500 Internal Server Error", false},
		{"POST /api/v1/admin/keys returned 503 Service Unavailable", false},
		{"dial tcp 10.0.0.1:4000: connection refused", false},
		{"dial tcp 10.4.0.4:443: i/o timeout", false},
		{"request canceled after 400ms", false},
	} {
		if got := isDefinite4xxRejection(fmt.Errorf("terraform apply: %s", tc.detail)); got != tc.definite {
			t.Errorf("isDefinite4xxRejection(%q) = %t, want %t", tc.detail, got, tc.definite)
		}
	}
	if isDefinite4xxRejection(nil) {
		t.Error("isDefinite4xxRejection(nil) = true")
	}
}

func TestAnnotationRetryConflictPreservesOptimisticLockForRuntimeUpdate(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := namespaced.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	enabled := true
	disabled := false
	key := &namespaced.VirtualKey{
		ObjectMeta: metav1.ObjectMeta{Name: "vk-conflict", Namespace: testTeamNamespace, UID: uuid.NewUUID()},
		Spec:       namespaced.VirtualKeySpec{ForProvider: namespaced.VirtualKeyParameters{Enabled: &enabled}},
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(key).Build()
	stale := key.DeepCopy()

	// Concurrent user edit flips enabled=false on the server.
	serverCopy := &namespaced.VirtualKey{}
	if err := kube.Get(t.Context(), client.ObjectKeyFromObject(key), serverCopy); err != nil {
		t.Fatal(err)
	}
	serverCopy.Spec.ForProvider.Enabled = &disabled
	if err := kube.Update(t.Context(), serverCopy); err != nil {
		t.Fatal(err)
	}

	external := &externalClient{kube: kube}
	if err := external.patchAnnotationsWithRetry(t.Context(), stale, map[string]string{createOutcomeUnknownAnnotation: "1"}); err != nil {
		t.Fatalf("patchAnnotationsWithRetry failed: %v", err)
	}
	// A subsequent full-object Update with stale must conflict rather than reverting enabled=false.
	if err := kube.Update(t.Context(), stale); !apierrors.IsConflict(err) {
		t.Fatalf("expected 409 Conflict on full Update after annotation conflict retry, got %v", err)
	}

	// Same check for deleteAnnotationsWithRetry.
	serverCopy = &namespaced.VirtualKey{}
	if err := kube.Get(t.Context(), client.ObjectKeyFromObject(key), serverCopy); err != nil {
		t.Fatal(err)
	}
	staleDel := serverCopy.DeepCopy()
	group := "updated-group"
	serverCopy.Spec.ForProvider.Group = &group
	if err := kube.Update(t.Context(), serverCopy); err != nil {
		t.Fatal(err)
	}
	if err := external.deleteAnnotationsWithRetry(t.Context(), staleDel, createOutcomeUnknownAnnotation); err != nil {
		t.Fatalf("deleteAnnotationsWithRetry failed: %v", err)
	}
	if err := kube.Update(t.Context(), staleDel); !apierrors.IsConflict(err) {
		t.Fatalf("expected 409 Conflict on full Update after deleteAnnotationsWithRetry conflict, got %v", err)
	}
}

func TestDeleteInterruptedCreateClearsCreateOutcomeUnknownAnnotation(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := namespaced.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	now := metav1.Now()
	key := &namespaced.VirtualKey{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "vk-interrupted",
			Namespace:         testTeamNamespace,
			UID:               uuid.NewUUID(),
			DeletionTimestamp: &now,
			Finalizers:        []string{"finalizer.managedresource.crossplane.io"},
			Annotations: map[string]string{
				meta.AnnotationKeyExternalCreatePending: "2026-12-17T00:00:00Z",
				createOutcomeUnknownAnnotation:          "2026-12-17T00:00:01Z",
			},
		},
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(key).Build()
	store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
	t.Cleanup(func() { _ = store.Remove(key) })
	dir := prepareWorkspaceFixture(t, store, key, nopSecretClient{})
	if err := writeJSON(filepath.Join(dir, stateFilename), fixtureState(`{"id":"vk-orphaned-1"}`)); err != nil {
		t.Fatal(err)
	}

	external := &externalClient{kube: kube, store: store, managementPoliciesEnabled: true, ExternalClient: managed.ExternalClientFns{
		DeleteFn: func(_ context.Context, mg xpresource.Managed) (managed.ExternalDelete, error) {
			if meta.GetExternalName(mg) != "vk-orphaned-1" {
				t.Fatalf("Delete external name = %q; want vk-orphaned-1", meta.GetExternalName(mg))
			}
			// Simulate Terraform clearing state after destroy.
			if err := writeJSON(filepath.Join(dir, stateFilename), map[string]any{"version": 4, "resources": []any{}}); err != nil {
				t.Fatal(err)
			}
			return managed.ExternalDelete{}, nil
		},
	}}

	// 1. Deletion Observe sees the state identity and requests Delete.
	obs, err := external.Observe(t.Context(), key)
	if err != nil || !obs.ResourceExists {
		t.Fatalf("first deletion Observe = (%+v, %v); want ResourceExists=true", obs, err)
	}
	// 2. Delete destroys the orphaned key and clears create-outcome-unknown.
	if _, err := external.Delete(t.Context(), key); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	// 3. Reload from API server (dropping in-memory external-name as runtime does) and re-Observe.
	reloaded := &namespaced.VirtualKey{}
	if err := kube.Get(t.Context(), client.ObjectKeyFromObject(key), reloaded); err != nil {
		t.Fatal(err)
	}
	if reloaded.GetAnnotations()[createOutcomeUnknownAnnotation] != "" {
		t.Fatalf("create-outcome-unknown still present after destroy: %v", reloaded.Annotations)
	}
	obs2, err := external.Observe(t.Context(), reloaded)
	if err != nil || obs2.ResourceExists {
		t.Fatalf("post-destroy Observe = (%+v, %v); want ResourceExists=false, nil err", obs2, err)
	}
}

func TestVirtualKeyEmptyLabelsRoundTrip(t *testing.T) {
	key := &namespaced.VirtualKey{
		Spec: namespaced.VirtualKeySpec{
			ForProvider: namespaced.VirtualKeyParameters{
				Labels: map[string]*string{},
			},
		},
	}
	raw, err := json.Marshal(key)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"labels":{}`) {
		t.Fatalf("marshaled VirtualKey dropped explicit empty labels map: %s", raw)
	}
	var decoded namespaced.VirtualKey
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Spec.ForProvider.Labels == nil || len(decoded.Spec.ForProvider.Labels) != 0 {
		t.Fatalf("decoded Labels = %#v; want non-nil empty map", decoded.Spec.ForProvider.Labels)
	}
	params, err := decoded.GetParameters()
	if err != nil {
		t.Fatal(err)
	}
	labels, ok := params["labels"].(map[string]any)
	if !ok || len(labels) != 0 {
		t.Fatalf("GetParameters labels = %#v (ok=%t); want empty map[string]any", params["labels"], ok)
	}
}

func TestAnnotationRetryDoesNotAdvanceStaleResourceVersion(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := namespaced.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).Build()
	enabled, disabled := true, false
	key := &namespaced.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: "vk-stale", Namespace: testTeamANamespace, UID: uuid.NewUUID()}}
	key.Spec.ForProvider.Enabled = &enabled
	if err := kube.Create(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	external := &externalClient{kube: kube}
	for _, tc := range []struct {
		name  string
		edit  *bool
		patch func(xpresource.Managed) error
		want  string
	}{
		{"add", &disabled, func(mg xpresource.Managed) error {
			return external.patchAnnotationsWithRetry(t.Context(), mg, map[string]string{"fixture": "added"})
		}, "added"},
		{"remove", &enabled, func(mg xpresource.Managed) error {
			return external.deleteAnnotationsWithRetry(t.Context(), mg, "fixture")
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stale := &namespaced.VirtualKey{}
			if err := kube.Get(t.Context(), client.ObjectKeyFromObject(key), stale); err != nil {
				t.Fatal(err)
			}
			edited := stale.DeepCopy()
			edited.Spec.ForProvider.Enabled = tc.edit
			if err := kube.Update(t.Context(), edited); err != nil {
				t.Fatal(err)
			}
			if err := tc.patch(stale); err != nil {
				t.Fatalf("annotation patch after conflict = %v", err)
			}
			// The runtime's next full-object Update must not revert the concurrent edit.
			if err := kube.Update(t.Context(), stale); !apierrors.IsConflict(err) {
				t.Fatalf("full Update of the stale object = %v; want a conflict", err)
			}
			fresh := &namespaced.VirtualKey{}
			if err := kube.Get(t.Context(), client.ObjectKeyFromObject(key), fresh); err != nil {
				t.Fatal(err)
			}
			if fresh.Spec.ForProvider.Enabled == nil || *fresh.Spec.ForProvider.Enabled != *tc.edit || fresh.GetAnnotations()["fixture"] != tc.want {
				t.Fatalf("stored enabled=%v fixture=%q; want %t and %q", fresh.Spec.ForProvider.Enabled, fresh.GetAnnotations()["fixture"], *tc.edit, tc.want)
			}
		})
	}
}

func TestObserveRecordsSensitiveDigestOnlyAfterPlan(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := cluster.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ref := xpv1.SecretReference{Name: "document", Namespace: "digest-team"}
	const inputKey = "value"
	const document = `{"routes":[]}`
	for _, tc := range []struct {
		name      string
		available bool
		lateInit  bool
		recorded  bool
	}{
		{name: "marked available without plan"},
		{name: "late initialized without plan", available: true, lateInit: true},
		{name: "planned up to date", available: true, recorded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := &cluster.Config{ObjectMeta: metav1.ObjectMeta{Name: "digest", UID: uuid.NewUUID()}}
			obj.Spec.ForProvider.DocumentSecretRef = &xpv1.SecretKeySelector{SecretReference: ref, Key: inputKey}
			meta.SetExternalName(obj, configExternalName)
			if tc.available {
				obj.SetConditions(xpv1.Available())
			}
			kube := fake.NewClientBuilder().WithScheme(scheme).Build()
			if err := kube.Create(t.Context(), obj); err != nil {
				t.Fatal(err)
			}
			store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
			t.Cleanup(func() { _ = store.Remove(obj) })
			prepareWorkspaceFixture(t, store, obj, workspaceSecretFixture{ref: ref, data: map[string][]byte{inputKey: []byte(document)}})
			key := sensitiveDigestKey(fixtureSetup())
			external := &externalClient{kube: kube, store: store, digestKey: key, managementPoliciesEnabled: true, ExternalClient: managed.ExternalClientFns{
				ObserveFn: func(_ context.Context, mg xpresource.Managed) (managed.ExternalObservation, error) {
					mg.SetConditions(xpv1.Available())
					return managed.ExternalObservation{ResourceExists: true, ResourceUpToDate: true, ResourceLateInitialized: tc.lateInit}, nil
				},
			}}
			if _, err := external.Observe(t.Context(), obj); err != nil {
				t.Fatal(err)
			}
			fresh := &cluster.Config{}
			if err := kube.Get(t.Context(), client.ObjectKeyFromObject(obj), fresh); err != nil {
				t.Fatal(err)
			}
			got := fresh.GetAnnotations()[appliedSensitiveDigestAnnotation]
			if recorded := got == sensitiveDigest(key, document); recorded != tc.recorded || (!tc.recorded && got != "") {
				t.Fatalf("applied digest %q recorded=%t, want %t", got, recorded, tc.recorded)
			}
		})
	}
}

func TestDeleteInterruptedCreateClearsOutcomeUnknown(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := namespaced.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).Build()
	key := &namespaced.VirtualKey{ObjectMeta: metav1.ObjectMeta{
		Name: "vk-interrupted", Namespace: testTeamANamespace, UID: uuid.NewUUID(),
		Finalizers: []string{"finalizer.managedresource.crossplane.io"},
		Annotations: map[string]string{
			meta.AnnotationKeyExternalCreatePending: legacyCreateSucceeded,
			createOutcomeUnknownAnnotation:          legacyCreateSucceeded,
		},
	}}
	key.SetWriteConnectionSecretToReference(&xpv1.LocalSecretReference{Name: "vk-interrupted-secret"})
	if err := kube.Create(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	if err := kube.Delete(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	deleting := &namespaced.VirtualKey{}
	if err := kube.Get(t.Context(), client.ObjectKeyFromObject(key), deleting); err != nil {
		t.Fatal(err)
	}
	store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
	t.Cleanup(func() { _ = store.Remove(key) })
	dir := prepareWorkspaceFixture(t, store, deleting, nopSecretClient{})
	statePath := filepath.Join(dir, stateFilename)
	if err := writeJSON(statePath, fixtureState(`{"id":"`+recordedID+`"}`)); err != nil {
		t.Fatal(err)
	}
	destroyed := 0
	external := &externalClient{kube: kube, store: store, managementPoliciesEnabled: true, ExternalClient: managed.ExternalClientFns{
		DeleteFn: func(_ context.Context, mg xpresource.Managed) (managed.ExternalDelete, error) {
			if meta.GetExternalName(mg) != recordedID {
				t.Fatalf("destroy targeted %q, want the recorded key", meta.GetExternalName(mg))
			}
			destroyed++
			return managed.ExternalDelete{}, writeJSON(statePath, tfjson.NewStateV4())
		},
	}}
	if obs, err := external.Observe(t.Context(), deleting); err != nil || !obs.ResourceExists {
		t.Fatalf("Observe before delete = (%+v, %v); want the recorded key to exist", obs, err)
	}
	if _, err := external.Delete(t.Context(), deleting); err != nil || destroyed != 1 {
		t.Fatalf("Delete = %v after %d destroys; want one successful destroy", err, destroyed)
	}
	// The runtime persists only status after Delete, so the next reconcile
	// reads the object without the in-memory external name.
	next := &namespaced.VirtualKey{}
	if err := kube.Get(t.Context(), client.ObjectKeyFromObject(key), next); err != nil {
		t.Fatal(err)
	}
	if meta.GetExternalName(next) != "" || next.GetAnnotations()[createOutcomeUnknownAnnotation] != "" {
		t.Fatalf("stored annotations after destroy = %v; want no external name and no outcome-unknown marker", next.GetAnnotations())
	}
	if obs, err := external.Observe(t.Context(), next); err != nil || obs.ResourceExists {
		t.Fatalf("Observe after delete = (%+v, %v); want the key gone so finalization can proceed", obs, err)
	}
}

func TestVirtualKeyPublicationFailureRevokesWithoutTouchingForeignSecret(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, namespaced.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	errLostResponse := errors.New("connection Secret patch response lost")
	for _, tc := range []struct {
		name    string
		mutate  func(context.Context, client.WithWatch, *corev1.Secret) error
		refused bool
	}{
		{name: "recreated with a new UID", refused: true, mutate: func(ctx context.Context, c client.WithWatch, s *corev1.Secret) error {
			if err := c.Delete(ctx, s); err != nil {
				return err
			}
			replacement := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name: s.Name, Namespace: s.Namespace, UID: uuid.NewUUID(), OwnerReferences: s.OwnerReferences,
			}}
			if err := c.Create(ctx, replacement); err != nil {
				return err
			}
			// The fake client restarts resourceVersion on create; advance it as a real API server would.
			meta.AddAnnotations(replacement, map[string]string{"fixture": "recreated"})
			return c.Update(ctx, replacement)
		}},
		{name: "filled by another writer", refused: true, mutate: func(ctx context.Context, c client.WithWatch, s *corev1.Secret) error {
			s.Data = map[string][]byte{"foreign": []byte("data")}
			return c.Update(ctx, s)
		}},
		{name: "taken over by another owner", refused: true, mutate: func(ctx context.Context, c client.WithWatch, s *corev1.Secret) error {
			s.OwnerReferences = nil
			return c.Update(ctx, s)
		}},
		{name: "committed but response lost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := &namespaced.VirtualKey{ObjectMeta: metav1.ObjectMeta{Namespace: testTeamNamespace, Name: testAppName, UID: uuid.NewUUID()}}
			obj.SetWriteConnectionSecretToReference(&xpv1.LocalSecretReference{Name: testConnectionName})
			secretPatches := 0
			var foreign *corev1.Secret
			kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, target client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if len((&client.PatchOptions{}).ApplyOptions(opts).DryRun) != 0 {
						return nil
					}
					if _, isSecret := target.(*corev1.Secret); !isSecret {
						return c.Patch(ctx, target, patch, opts...)
					}
					secretPatches++
					if secretPatches > 1 {
						return c.Patch(ctx, target, patch, opts...)
					}
					if tc.mutate == nil {
						if err := c.Patch(ctx, target, patch, opts...); err != nil {
							return err
						}
						return errLostResponse
					}
					current := &corev1.Secret{}
					if err := c.Get(ctx, client.ObjectKeyFromObject(target), current); err != nil {
						return err
					}
					if err := tc.mutate(ctx, c, current); err != nil {
						t.Fatal(err)
					}
					foreign = &corev1.Secret{}
					if err := c.Get(ctx, client.ObjectKeyFromObject(target), foreign); err != nil {
						t.Fatal(err)
					}
					return c.Patch(ctx, target, patch, opts...)
				},
			}).Build()
			store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
			t.Cleanup(func() { _ = store.Remove(obj) })
			dir := prepareWorkspaceFixture(t, store, obj, nopSecretClient{})
			revoked := 0
			external := &externalClient{kube: kube, store: store, managementPoliciesEnabled: true, ExternalClient: managed.ExternalClientFns{
				CreateFn: func(_ context.Context, mg xpresource.Managed) (managed.ExternalCreation, error) {
					if err := writeJSON(filepath.Join(dir, stateFilename), fixtureState(`{"id":"`+recordedID+`"}`)); err != nil {
						t.Fatal(err)
					}
					meta.SetExternalName(mg, recordedID)
					return managed.ExternalCreation{ConnectionDetails: managed.ConnectionDetails{testCredential: []byte(testMinted)}}, nil
				},
				DeleteFn: func(context.Context, xpresource.Managed) (managed.ExternalDelete, error) {
					revoked++
					return managed.ExternalDelete{}, nil
				},
			}}
			_, err := external.Create(t.Context(), obj)
			wantErr := errLostResponse
			if tc.refused {
				wantErr = errReservationChanged
			}
			if !errors.Is(err, wantErr) || !strings.Contains(err.Error(), "newly minted key revoked") || revoked != 1 {
				t.Fatalf("Create = %v after %d revocations; want %v with the key revoked once", err, revoked, wantErr)
			}
			secret := &corev1.Secret{}
			if err := kube.Get(t.Context(), client.ObjectKey{Namespace: testTeamNamespace, Name: testConnectionName}, secret); err != nil {
				t.Fatal(err)
			}
			if !tc.refused {
				if len(secret.Data) != 0 {
					t.Fatalf("revoked token left in the connection Secret: %v", secret.Data)
				}
				return
			}
			if secretPatches != 1 || secret.UID != foreign.UID || secret.ResourceVersion != foreign.ResourceVersion || len(secret.Data[testCredential]) != 0 {
				t.Fatalf("refused publication changed the Secret after %d patches: %+v", secretPatches, secret)
			}
		})
	}
}

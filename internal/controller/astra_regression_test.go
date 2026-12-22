package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	xpcontroller "github.com/crossplane/crossplane-runtime/v2/pkg/controller"
	"github.com/crossplane/crossplane-runtime/v2/pkg/feature"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	tfjson "github.com/crossplane/upjet/v2/pkg/resource/json"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	namespaced "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/busbar/v1alpha1"
	"github.com/GetBusbar/busbar-iac-crossplane/config"
)

// H1: conflict retry revalidates Secret ownership/UID/emptiness and rollback only deletes keys matching minted details.
func TestPublishMintedCredentialsConflictRevalidatesAndRollbackPreservesOtherKeys(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := namespaced.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	key := &namespaced.VirtualKey{ObjectMeta: metav1.ObjectMeta{
		Name: "vk-h1", Namespace: testTeamANamespace, UID: uuid.NewUUID(),
	}}
	reserved := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "vk-h1-sec", Namespace: testTeamANamespace, UID: uuid.NewUUID(),
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(key, namespaced.VirtualKey_GroupVersionKind)},
	}}
	otherOwner := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "vk-h1-other", Namespace: testTeamANamespace, UID: uuid.NewUUID(),
	}}

	var patchCalls int
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(reserved, otherOwner).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if sec, ok := obj.(*corev1.Secret); ok && sec.Name == reserved.Name {
					patchCalls++
					if patchCalls == 1 {
						// First patch loses a race while a concurrent writer wrote an unrelated key.
						cur := &corev1.Secret{}
						if err := c.Get(ctx, client.ObjectKeyFromObject(reserved), cur); err != nil {
							return err
						}
						cur.Data = map[string][]byte{"concurrent": []byte("keep")}
						if err := c.Update(ctx, cur); err != nil {
							return err
						}
						return apierrors.NewConflict(corev1.Resource("secrets"), reserved.Name, errors.New("conflict"))
					}
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()

	ext := &externalClient{kube: kube}
	minted := managed.ConnectionDetails{credentialToken: []byte("secret-value")}
	if err := ext.publishMintedCredentials(t.Context(), key, reserved, minted); !errors.Is(err, errReservationChanged) {
		t.Fatalf("publishMintedCredentials = %v, want errReservationChanged", err)
	}

	// Verify clearPublishedConnectionSecret deletes only matching minted keys, preserving other keys.
	reserved.Data = map[string][]byte{
		credentialToken: []byte("secret-value"),
		"other":         []byte("do-not-delete"),
		"modified":      []byte("different"),
	}
	reserved.Annotations = nil
	kube2 := fake.NewClientBuilder().WithScheme(scheme).WithObjects(reserved).Build()
	ext2 := &externalClient{kube: kube2}
	rollback := managed.ConnectionDetails{credentialToken: []byte("secret-value"), "modified": []byte("minted-value")}
	if err := ext2.clearPublishedConnectionSecret(t.Context(), key, reserved, rollback); err != nil {
		t.Fatalf("clearPublishedConnectionSecret = %v", err)
	}
	after := &corev1.Secret{}
	if err := kube2.Get(t.Context(), client.ObjectKeyFromObject(reserved), after); err != nil {
		t.Fatal(err)
	}
	if _, ok := after.Data[credentialToken]; ok {
		t.Fatal("minted token key should have been removed during rollback")
	}
	if string(after.Data["other"]) != "do-not-delete" || string(after.Data["modified"]) != "different" {
		t.Fatalf("rollback altered an unrelated key or a minted key that another writer replaced: %#v", after.Data)
	}

	// A token that another writer replaced after minting must survive rollback.
	reserved.Data = map[string][]byte{credentialToken: []byte("replacement")}
	kube3 := fake.NewClientBuilder().WithScheme(scheme).WithObjects(reserved).Build()
	ext3 := &externalClient{kube: kube3}
	if err := ext3.clearPublishedConnectionSecret(t.Context(), key, reserved, rollback); err != nil {
		t.Fatalf("clearPublishedConnectionSecret with a replaced token = %v", err)
	}
	replaced := &corev1.Secret{}
	if err := kube3.Get(t.Context(), client.ObjectKeyFromObject(reserved), replaced); err != nil {
		t.Fatal(err)
	}
	if string(replaced.Data[credentialToken]) != "replacement" {
		t.Fatalf("rollback altered a replaced token: %#v", replaced.Data)
	}
}

// H2: corrupt Terraform state must not be discarded during deletion when outcome-unknown is set and external-name is empty.
func TestPrepareStateDeletionPreservesCorruptStateOnOutcomeUnknown(t *testing.T) {
	key := &namespaced.VirtualKey{ObjectMeta: metav1.ObjectMeta{
		Name: "vk-h2", Namespace: testTeamANamespace, UID: uuid.NewUUID(),
		DeletionTimestamp: &metav1.Time{Time: time.Now()},
		Finalizers:        []string{managed.FinalizerName},
		Annotations: map[string]string{
			createOutcomeUnknownAnnotation: legacyCreateSucceeded,
		},
	}}
	store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
	t.Cleanup(func() { _ = store.Remove(key) })

	dir := workspaceDir(key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, stateFilename)
	const corrupt = "{corrupt"
	if err := os.WriteFile(statePath, []byte(corrupt), 0o600); err != nil {
		t.Fatal(err)
	}
	key.SetWriteConnectionSecretToReference(&xpv1.LocalSecretReference{Name: "vk-h2-sec"})
	setup := terraform.Setup{Configuration: map[string]any{credentialToken: "tok"}}
	_, err := store.prepare(t.Context(), nopSecretClient{}, key, setup, config.GetProvider().Resources[virtualKeyKind])
	if !errors.Is(err, errCorruptTerraformState) {
		t.Fatalf("prepareState = %v, want errCorruptTerraformState", err)
	}
	got, readErr := os.ReadFile(statePath)
	if readErr != nil || string(got) != corrupt {
		t.Fatalf("corrupt state file modified/removed: (%q, %v)", string(got), readErr)
	}
}

// M1: create-outcome-unknown annotation counts as a create marker so deletion does not short-circuit as neverCreated.
func TestHasCreateMarkerIncludesOutcomeUnknownAnnotation(t *testing.T) {
	key := &namespaced.VirtualKey{ObjectMeta: metav1.ObjectMeta{
		Name: "vk-m1", Namespace: testTeamANamespace, UID: uuid.NewUUID(),
		Annotations: map[string]string{createOutcomeUnknownAnnotation: legacyCreateSucceeded},
	}}
	if !hasCreateMarker(key) {
		t.Fatal("hasCreateMarker() = false when create-outcome-unknown annotation is present")
	}
}

// M2: if Delete succeeds on interrupted create and clearing annotations fails, recovered external-name remains persisted.
func TestDeleteInterruptedCreatePersistsExternalNameOnAnnotationClearFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := namespaced.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	const recordedID = "key_m2_recovered"
	key := &namespaced.VirtualKey{ObjectMeta: metav1.ObjectMeta{
		Name: "vk-m2", Namespace: testTeamANamespace, UID: uuid.NewUUID(),
		Finalizers: []string{managed.FinalizerName},
		Annotations: map[string]string{
			createOutcomeUnknownAnnotation: legacyCreateSucceeded,
		},
	}}
	key.SetWriteConnectionSecretToReference(&xpv1.LocalSecretReference{Name: "vk-m2-secret"})

	var deletePatches int
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(key).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if vk, ok := obj.(*namespaced.VirtualKey); ok && vk.GetAnnotations()[createOutcomeUnknownAnnotation] == "" {
					deletePatches++
					return errors.New("simulated apiserver error clearing annotations")
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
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
	ext := &externalClient{
		kube:                      kube,
		store:                     store,
		managementPoliciesEnabled: true,
		ExternalClient: managed.ExternalClientFns{
			DeleteFn: func(context.Context, xpresource.Managed) (managed.ExternalDelete, error) {
				return managed.ExternalDelete{}, writeJSON(statePath, tfjson.NewStateV4())
			},
		},
	}
	if obs, err := ext.Observe(t.Context(), deleting); err != nil || !obs.ResourceExists {
		t.Fatalf("Observe before delete = (%+v, %v); want exists", obs, err)
	}
	if _, err := ext.Delete(t.Context(), deleting); err == nil || deletePatches == 0 {
		t.Fatalf("expected annotation clear failure error, got err=%v deletePatches=%d", err, deletePatches)
	}
	next := &namespaced.VirtualKey{}
	if err := kube.Get(t.Context(), client.ObjectKeyFromObject(key), next); err != nil {
		t.Fatal(err)
	}
	if meta.GetExternalName(next) != recordedID {
		t.Fatalf("persisted external-name = %q, want %q after annotation clear failure", meta.GetExternalName(next), recordedID)
	}
}

// M3: workspaceSensitiveDigest ignores sensitive inputs listed in lifecycle.ignore_changes unless allowIgnored=true.
func TestWorkspaceSensitiveDigestRespectsAllowIgnoredFlag(t *testing.T) {
	hook := &namespaced.Hook{ObjectMeta: metav1.ObjectMeta{Name: "hk-m3", Namespace: testTeamANamespace, UID: uuid.NewUUID()}}
	dir := workspaceDir(hook)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	mainTF := map[string]any{
		terraformResourceKey: map[string]any{
			hookKind: map[string]any{
				terraformLabel(hook.GetName()): map[string]any{
					settingsAttribute: `{"token":"abc"}`,
					"lifecycle": map[string]any{
						"ignore_changes": []string{settingsAttribute},
					},
				},
			},
		},
	}
	if err := writeJSON(filepath.Join(dir, mainFilename), mainTF); err != nil {
		t.Fatal(err)
	}
	digestKey := []byte("0123456789abcdef0123456789abcdef")
	if got, err := workspaceSensitiveDigest(hook, digestKey, false); err != nil || got != "" {
		t.Fatalf("workspaceSensitiveDigest(allowIgnored=false) = (%q, %v); want empty", got, err)
	}
	if got, err := workspaceSensitiveDigest(hook, digestKey, true); err != nil || got == "" {
		t.Fatalf("workspaceSensitiveDigest(allowIgnored=true) = (%q, %v); want non-empty", got, err)
	}
}

type fakeGate struct {
	mu  sync.Mutex
	cbs []func()
}

func (g *fakeGate) Register(cb func(), _ ...schema.GroupVersionKind) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cbs = append(g.cbs, cb)
}

func (g *fakeGate) Set(_ schema.GroupVersionKind, _ bool) bool {
	return false
}

func (g *fakeGate) trigger() {
	g.mu.Lock()
	cbs := append([]func(){}, g.cbs...)
	g.mu.Unlock()
	for _, cb := range cbs {
		cb()
	}
}

var _ xpcontroller.Gate = (*fakeGate)(nil)

type stubGateManager struct {
	manager.Manager
	runnables []manager.Runnable
	logger    logr.Logger
}

func (m *stubGateManager) Add(r manager.Runnable) error {
	m.runnables = append(m.runnables, r)
	return nil
}

func (m *stubGateManager) GetLogger() logr.Logger { return m.logger }

// M7: RegisterGatedSetup propagates setup failures via manager runnable and logs errors.
func TestRegisterGatedSetupPropagatesSetupError(t *testing.T) {
	mgr := &stubGateManager{logger: logr.Discard()}
	gate := &fakeGate{}
	wantErr := errors.New("boom")
	err := RegisterGatedSetup(mgr, logging.NewNopLogger(), gate, func() error { return wantErr }, "unable to setup reconciler", namespaced.VirtualKey_GroupVersionKind)
	if err != nil {
		t.Fatalf("RegisterGatedSetup returned %v", err)
	}
	if len(mgr.runnables) != 1 {
		t.Fatalf("registered %d runnables, want 1", len(mgr.runnables))
	}
	gate.trigger()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	runErr := mgr.runnables[0].Start(ctx)
	if !errors.Is(runErr, wantErr) || !strings.Contains(runErr.Error(), "unable to setup reconciler") {
		t.Fatalf("runnable error = %v, want wrapped %v", runErr, wantErr)
	}
}

// L1: unrelated finalizers do not suppress orphan cleanup.
func TestCleanupOrphanWorkspaceIgnoresForeignFinalizers(t *testing.T) {
	key := &namespaced.VirtualKey{ObjectMeta: metav1.ObjectMeta{
		Name: "vk-l1", Namespace: testTeamANamespace, UID: uuid.NewUUID(),
		Finalizers: []string{"custom.example.com/keep"},
	}}
	store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
	dir := workspaceDir(key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cleanupOrphanWorkspace(store, key); err != nil {
		t.Fatalf("cleanupOrphanWorkspace = %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected orphan workspace dir removed despite foreign finalizer, stat err = %v", err)
	}
}

// L1: a workspace that cannot be removed is reported by cleanup and joined to the Observe error.
func TestCleanupOrphanWorkspaceReturnsRemoveError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	t.Setenv("TMPDIR", t.TempDir())
	store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
	unremovable := func(t *testing.T, name string) (*namespaced.VirtualKey, string) {
		t.Helper()
		key := &namespaced.VirtualKey{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: testTeamANamespace, UID: uuid.NewUUID(),
		}}
		dir := workspaceDir(key)
		locked := filepath.Join(dir, "locked")
		if err := os.MkdirAll(locked, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(locked, "file"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
		return key, dir
	}

	t.Run("cleanup", func(t *testing.T) {
		key, dir := unremovable(t, "vk-l1-cleanup")
		if err := cleanupOrphanWorkspace(store, key); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("cleanupOrphanWorkspace = %v, want os.ErrPermission", err)
		}
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("workspace dir should remain after a failed removal, stat err = %v", err)
		}
	})
	t.Run("observe", func(t *testing.T) {
		key, _ := unremovable(t, "vk-l1-observe")
		observeErr := errors.New("observe failed")
		ext := &externalClient{
			store:                     store,
			managementPoliciesEnabled: true,
			ExternalClient: managed.ExternalClientFns{
				ObserveFn: func(context.Context, xpresource.Managed) (managed.ExternalObservation, error) {
					return managed.ExternalObservation{}, observeErr
				},
			},
		}
		if _, err := ext.Observe(t.Context(), key); !errors.Is(err, observeErr) || !errors.Is(err, os.ErrPermission) {
			t.Fatalf("Observe = %v, want the observe error joined with os.ErrPermission", err)
		}
	})
}

// L3: extendRedactionVariants skips redundant escaped variant when escaped == literal.
func TestExtendRedactionVariantsDeduplicatesUnchangedEscape(t *testing.T) {
	variants := extendRedactionVariants(nil, []string{"plain-secret-value"})
	if len(variants) != 1 || variants[0] != "plain-secret-value" {
		t.Fatalf("variants for plain value = %#v, want single entry", variants)
	}
	variantsEsc := extendRedactionVariants(nil, []string{"has${template}var"})
	if len(variantsEsc) != 2 {
		t.Fatalf("variants for template value = %#v, want 2 entries (literal + escaped)", variantsEsc)
	}
}

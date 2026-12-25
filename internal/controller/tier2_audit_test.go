package controller

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/feature"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	tfjson "github.com/crossplane/upjet/v2/pkg/resource/json"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"

	namespaced "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/busbar/v1alpha1"
	"github.com/GetBusbar/busbar-iac-crossplane/config"
)

// R2: prepareState clears Terraform's tainted status on reused state once a
// recovered create has an external name and no create-outcome-unknown marker.
func TestPrepareStateClearsTaintOnRecoveredCreate(t *testing.T) {
	key := &namespaced.VirtualKey{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "vk-recovered",
			Namespace: testTeamANamespace,
			UID:       uuid.NewUUID(),
			Annotations: map[string]string{
				meta.AnnotationKeyExternalName: "vk_recovered_1",
			},
		},
	}
	store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
	t.Cleanup(func() { _ = store.Remove(key) })

	dir := workspaceDir(key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, stateFilename)
	tainted := tfjson.NewStateV4()
	tainted.Resources = []tfjson.ResourceStateV4{{
		Instances: []tfjson.InstanceObjectStateV4{{
			Status:        "tainted",
			AttributesRaw: []byte(`{"id":"vk_recovered_1"}`),
		}},
	}}
	if err := writeJSON(statePath, tainted); err != nil {
		t.Fatal(err)
	}

	setup := terraform.Setup{Configuration: map[string]any{credentialToken: "tok"}}
	if _, err := store.prepare(t.Context(), nopSecretClient{}, key, setup, config.GetProvider().Resources[virtualKeyKind]); err != nil {
		t.Fatalf("prepare() failed: %v", err)
	}

	got, err := readState(statePath)
	if err != nil {
		t.Fatalf("readState() failed: %v", err)
	}
	if len(got.Resources) != 1 || len(got.Resources[0].Instances) != 1 {
		t.Fatalf("unexpected state resources: %#v", got.Resources)
	}
	if got.Resources[0].Instances[0].Status != "" {
		t.Fatalf("instance status = %q, want empty (untainted)", got.Resources[0].Instances[0].Status)
	}
}

// R3: observeDeletion refuses finalization whenever create-outcome-unknown is
// set, even when external-name is non-empty (e.g. a re-created key).
func TestObserveDeletionGuardsCreateOutcomeUnknownWithExternalName(t *testing.T) {
	now := metav1.Now()
	key := &namespaced.VirtualKey{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "vk-recreated",
			Namespace:         testTeamANamespace,
			UID:               uuid.NewUUID(),
			DeletionTimestamp: &now,
			Finalizers:        []string{"finalizer.managedresource.crossplane.io"},
			Annotations: map[string]string{
				meta.AnnotationKeyExternalName: "vk_old_id",
				createOutcomeUnknownAnnotation: "2026-12-25T00:00:00Z",
			},
		},
	}
	store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
	t.Cleanup(func() { _ = store.Remove(key) })

	dir := workspaceDir(key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Empty workspace state (e.g. after pod restart) with non-empty external-name.
	if err := writeJSON(filepath.Join(dir, stateFilename), tfjson.NewStateV4()); err != nil {
		t.Fatal(err)
	}

	ext := &externalClient{store: store}
	_, err := ext.observeDeletion(t.Context(), key)
	if err == nil || err.Error() != errCreateOutcomeUnknown.Error() {
		t.Fatalf("observeDeletion() error = %v, want %v", err, errCreateOutcomeUnknown)
	}
}

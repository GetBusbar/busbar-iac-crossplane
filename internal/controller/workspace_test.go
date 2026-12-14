package controller

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/feature"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/upjet/v2/pkg/resource"
	tfjson "github.com/crossplane/upjet/v2/pkg/resource/json"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	kexec "k8s.io/utils/exec"
	exectest "k8s.io/utils/exec/testing"

	cluster "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/busbar/v1alpha1"
	namespaced "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/busbar/v1alpha1"
	"github.com/GetBusbar/busbar-iac-crossplane/config"
	"github.com/GetBusbar/busbar-iac-crossplane/internal/clients"
)

func TestTerraformLiteralRoundTrip(t *testing.T) {
	for _, literal := range []string{
		`${file("/fixture")}`,
		`%{ if true }token%{ endif }`,
		`keep $${existing} and %%{existing} exactly`,
		`{"settings": ["${placeholder}","%{directive}"]}`,
	} {
		escaped := clients.EscapeTerraformTemplate(literal)
		expr, diagnostics := hclsyntax.ParseTemplate([]byte(escaped), "fixture", hcl.InitialPos)
		if diagnostics.HasErrors() {
			t.Fatal(diagnostics)
		}
		value, diagnostics := expr.Value(&hcl.EvalContext{})
		if diagnostics.HasErrors() || value.AsString() != literal {
			t.Fatalf("serialized literal = %v (%v), want %q", value, diagnostics, literal)
		}
	}
}

func TestConfigWorkspaceStartsWithoutSyntheticResource(t *testing.T) {
	flags := &feature.Flags{}
	store := NewWorkspaceStore(logging.NewNopLogger(), flags)
	store.DisableCLI()
	for _, identity := range []string{"", "config"} {
		obj := &cluster.Config{ObjectMeta: metav1.ObjectMeta{Name: "2.config", UID: uuid.NewUUID()}}
		meta.SetExternalName(obj, identity)
		t.Cleanup(func() { _ = store.Remove(obj) })
		setup := terraform.Setup{Version: "1.5.7", Requirement: terraform.ProviderRequirement{Source: "getbusbar/busbar"}}
		cfg := config.GetProvider().Resources[obj.GetTerraformResourceType()]
		if _, err := store.Workspace(context.Background(), nil, obj, setup, cfg); err != nil {
			t.Fatal(err)
		}
		state, err := readState(filepath.Join(workspaceDir(obj), stateFilename))
		if err != nil {
			t.Fatal(err)
		}
		if identity == "" {
			if state.GetAttributes() != nil {
				t.Fatalf("unannotated Config seeded state: %s", state.GetAttributes())
			}
			continue
		}
		var attrs struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(state.GetAttributes(), &attrs); err != nil || attrs.ID != identity {
			t.Fatalf("adopted state ID = %q, error = %v", attrs.ID, err)
		}
		data, err := os.ReadFile(filepath.Join(workspaceDir(obj), mainFilename))
		if err != nil {
			t.Fatal(err)
		}
		if !terraformIdentifier.MatchString(state.Resources[0].Name) || state.Resources[0].Name != terraformLabel(obj.GetName()) ||
			obj.GetName() != "2.config" {
			t.Fatalf("unexpected state label %q for object %q", state.Resources[0].Name, obj.GetName())
		}
		var main struct {
			Resource map[string]map[string]json.RawMessage `json:"resource"`
		}
		if err := json.Unmarshal(data, &main); err != nil || main.Resource[obj.GetTerraformResourceType()][state.Resources[0].Name] == nil {
			t.Fatalf("main configuration address differs from state: %s (%v)", data, err)
		}
	}
}

func TestDeletionRecoversAndRechecksExternalIdentity(t *testing.T) {
	for _, object := range []resource.Terraformed{&cluster.VirtualKey{}, &namespaced.Hook{}} {
		t.Run(object.GetTerraformResourceType(), func(t *testing.T) {
			object.SetUID(uuid.NewUUID())
			object.SetName("2.checkout")
			now := metav1.Now()
			object.SetDeletionTimestamp(&now)
			meta.SetExternalName(object, "recorded-id")
			dir := workspaceDir(object)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			path := filepath.Join(dir, stateFilename)
			state := tfjson.NewStateV4()
			state.Resources = []tfjson.ResourceStateV4{{Instances: []tfjson.InstanceObjectStateV4{{AttributesRaw: []byte(`{"id":"recorded-id"}`)}}}}
			address := object.GetTerraformResourceType() + "." + terraformLabel(object.GetName())
			executor := &exectest.FakeExec{CommandScript: []exectest.FakeCommandAction{
				importFixture(t, address, func() ([]byte, []byte, error) {
					return nil, nil, writeJSON(path, state)
				}),
				importFixture(t, address, func() ([]byte, []byte, error) {
					return []byte("Cannot import non-existent remote object"), nil, errors.New("not found")
				}),
			}}
			external := &externalClient{executor: executor}
			got, err := external.Observe(context.Background(), object)
			if err != nil || !got.ResourceExists {
				t.Fatalf("recovery = %#v, %v", got, err)
			}
			// Model Terraform destroy removing the instance.
			if err := writeJSON(path, tfjson.NewStateV4()); err != nil {
				t.Fatal(err)
			}
			got, err = external.Observe(context.Background(), object)
			if err != nil || got.ResourceExists || executor.CommandCalls != 2 {
				t.Fatalf("post-delete verification = %#v, %v, calls %d", got, err, executor.CommandCalls)
			}
		})
	}
}

func importFixture(t *testing.T, address string, action exectest.FakeAction) exectest.FakeCommandAction {
	t.Helper()
	return func(command string, args ...string) kexec.Cmd {
		want := []string{"import", "-input=false", "-lock=false", address, "recorded-id"}
		if command != "terraform" || !slices.Equal(args, want) {
			t.Fatalf("import command = %s %v, want terraform %v", command, args, want)
		}
		return &exectest.FakeCmd{CombinedOutputScript: []exectest.FakeAction{action}}
	}
}

func TestVirtualKeyRequiresConnectionSecretBeforeCreate(t *testing.T) {
	ctx := context.Background()
	external := &externalClient{}
	clusterKey := &cluster.VirtualKey{}
	localKey := &namespaced.VirtualKey{}
	if _, err := external.Create(ctx, clusterKey); err == nil {
		t.Fatal("cluster VirtualKey allowed to mint without a destination")
	}
	if _, err := external.Create(ctx, localKey); err == nil {
		t.Fatal("namespaced VirtualKey allowed to mint without a destination")
	}
	clusterKey.SetWriteConnectionSecretToReference(&xpv1.SecretReference{Name: "connection", Namespace: "team"})
	localKey.SetWriteConnectionSecretToReference(&xpv1.LocalSecretReference{Name: "connection"})
	if err := requireConnectionSecret(clusterKey); err != nil {
		t.Fatal(err)
	}
	if err := requireConnectionSecret(localKey); err != nil {
		t.Fatal(err)
	}
}

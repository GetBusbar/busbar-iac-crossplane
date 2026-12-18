package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/feature"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	ujconfig "github.com/crossplane/upjet/v2/pkg/config"
	upjet "github.com/crossplane/upjet/v2/pkg/controller"
	"github.com/crossplane/upjet/v2/pkg/resource"
	tfjson "github.com/crossplane/upjet/v2/pkg/resource/json"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/uuid"
	kexec "k8s.io/utils/exec"
	exectest "k8s.io/utils/exec/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cluster "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/busbar/v1alpha1"
	namespaced "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/busbar/v1alpha1"
	"github.com/GetBusbar/busbar-iac-crossplane/config"
	"github.com/GetBusbar/busbar-iac-crossplane/internal/clients"
)

const (
	testProviderSource   = "getbusbar/busbar"
	testTerraformVersion = "1.5.7"
	testCredential       = "credential"
	testMinted           = "minted"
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
		setup := terraform.Setup{Version: testTerraformVersion, Requirement: terraform.ProviderRequirement{Source: testProviderSource}}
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

const (
	recordedID         = "recorded-id"
	testAppName        = "app"
	testAuditHook      = "audit"
	testTeamNamespace  = "team"
	testTeamANamespace = "team-a"
	testAdminToken     = "fixture-admin-token"
	testConnectionName = "connection"
)

func fixtureState(attrs string) *tfjson.StateV4 {
	state := tfjson.NewStateV4()
	state.Resources = []tfjson.ResourceStateV4{{Instances: []tfjson.InstanceObjectStateV4{{AttributesRaw: []byte(attrs)}}}}
	return state
}

func TestWorkspaceStateUsesExternalIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, externalName, attrs, want string
		deleting                        bool
	}{
		{"foreign ID", recordedID, `{"id":"foreign"}`, "", true},
		{"missing ID", recordedID, `{"name":"foreign"}`, "", true},
		{"non-string ID", recordedID, `{"id":42}`, "", true},
		{"no deletion identity", "", `{"id":"foreign"}`, "", true},
		{"recover creation", "", `{"id":"new-key"}`, "new-key", false},
		{"mismatched observation", recordedID, `{"id":"foreign"}`, recordedID, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := &cluster.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: testAppName, UID: uuid.NewUUID()}}
			meta.SetExternalName(obj, tc.externalName)
			if tc.deleting {
				now := metav1.Now()
				obj.SetDeletionTimestamp(&now)
			}
			store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
			store.DisableCLI()
			t.Cleanup(func() { _ = store.Remove(obj) })
			dir := workspaceDir(obj)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, stateFilename)
			if err := writeJSON(path, fixtureState(tc.attrs)); err != nil {
				t.Fatal(err)
			}
			cfg := config.GetProvider().Resources[obj.GetTerraformResourceType()]
			setup := terraform.Setup{Requirement: terraform.ProviderRequirement{Source: testProviderSource}}
			if _, err := store.Workspace(t.Context(), nil, obj, setup, cfg); err != nil {
				t.Fatal(err)
			}
			state, err := readState(path)
			if err != nil || stateIdentity(state, obj.GetTerraformResourceType()) != tc.want {
				t.Fatalf("prepared identity = %q (%v), want %q", stateIdentity(state, obj.GetTerraformResourceType()), err, tc.want)
			}
			if tc.externalName == "" {
				external := &externalClient{ExternalClient: managed.ExternalClientFns{
					DeleteFn: func(context.Context, xpresource.Managed) (managed.ExternalDelete, error) {
						t.Fatal("destroy called without an external name")
						return managed.ExternalDelete{}, nil
					},
				}}
				if _, err := external.Delete(t.Context(), obj); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestDeletionRecoversAndRechecksExternalIdentity(t *testing.T) {
	for _, object := range []resource.Terraformed{&cluster.VirtualKey{}, &namespaced.Hook{}} {
		t.Run(object.GetTerraformResourceType(), func(t *testing.T) {
			object.SetUID(uuid.NewUUID())
			object.SetName("2.checkout")
			now := metav1.Now()
			object.SetDeletionTimestamp(&now)
			meta.SetExternalName(object, recordedID)
			dir := workspaceDir(object)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			path := filepath.Join(dir, stateFilename)
			identityField := "id"
			if object.GetTerraformResourceType() == hookKind {
				identityField = "name"
			}
			state := fixtureState(`{"` + identityField + `":"` + recordedID + `"}`)
			if err := writeJSON(path, fixtureState(`{"`+identityField+`":"foreign"}`)); err != nil {
				t.Fatal(err)
			}
			address := object.GetTerraformResourceType() + "." + terraformLabel(object.GetName())
			executor := &exectest.FakeExec{CommandScript: []exectest.FakeCommandAction{
				importFixture(t, address, func() ([]byte, []byte, error) {
					return nil, nil, writeJSON(path, state)
				}),
				importFixture(t, address, func() ([]byte, []byte, error) {
					return []byte("Cannot import non-existent remote object"), nil, errors.New("not found")
				}),
			}}
			destroyed := false
			external := &externalClient{executor: executor, ExternalClient: managed.ExternalClientFns{
				DeleteFn: func(_ context.Context, mg xpresource.Managed) (managed.ExternalDelete, error) {
					current, err := readState(path)
					if err != nil || !stateMatchesIdentity(current, object) || meta.GetExternalName(mg) != recordedID {
						t.Fatalf("destroy would use the wrong identity: %v", err)
					}
					destroyed = true
					return managed.ExternalDelete{}, writeJSON(path, tfjson.NewStateV4())
				},
			}}
			if _, err := external.Delete(t.Context(), object); err == nil || destroyed {
				t.Fatal("Delete accepted stale workspace state before import")
			}
			got, err := external.Observe(t.Context(), object)
			if err != nil || !got.ResourceExists {
				t.Fatalf("recovery = %#v, %v", got, err)
			}
			if _, err := external.Delete(t.Context(), object); err != nil || !destroyed {
				t.Fatalf("validated external identity was not destroyed: %v", err)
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
		want := []string{terraformImport, terraformNoInput, terraformNoLock, address, recordedID}
		if command != "terraform" || !slices.Equal(args, want) {
			t.Fatalf("import command = %s %v, want terraform %v", command, args, want)
		}
		return &exectest.FakeCmd{CombinedOutputScript: []exectest.FakeAction{action}}
	}
}

func TestVirtualKeyRequiresConnectionSecretBeforeCreate(t *testing.T) {
	ctx := t.Context()
	external := &externalClient{kube: fake.NewClientBuilder().Build()}
	clusterKey := &cluster.VirtualKey{}
	localKey := &namespaced.VirtualKey{}
	if _, err := external.Create(ctx, clusterKey); err == nil {
		t.Fatal("cluster VirtualKey allowed to mint without a destination")
	}
	if _, err := external.Create(ctx, localKey); err == nil {
		t.Fatal("namespaced VirtualKey allowed to mint without a destination")
	}
	clusterKey.SetWriteConnectionSecretToReference(&xpv1.SecretReference{Name: testConnectionName, Namespace: testTeamNamespace})
	localKey.SetWriteConnectionSecretToReference(&xpv1.LocalSecretReference{Name: testConnectionName})
	if err := requireConnectionSecret(clusterKey); err != nil {
		t.Fatal(err)
	}
	if err := requireConnectionSecret(localKey); err != nil {
		t.Fatal(err)
	}
}

func TestVirtualKeyReservesConnectionSecretBeforeMint(t *testing.T) {
	const name = testConnectionName
	const namespace = "team"

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, cluster.AddToScheme, namespaced.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	for _, scope := range []string{"cluster", "namespaced"} {
		for _, scenario := range []string{"free", "owned", "uncontrolled", "different UID", "create denied", "patch denied", "immutable", "no Kubernetes client"} {
			t.Run(scope+"/"+scenario, func(t *testing.T) {
				keyMeta := metav1.ObjectMeta{Name: "app", UID: uuid.NewUUID()}
				var key xpresource.Managed
				var desired *corev1.Secret
				var publish func(context.Context, client.Client, managed.ConnectionDetails) (bool, error)
				if scope == "cluster" {
					obj := &cluster.VirtualKey{ObjectMeta: keyMeta}
					obj.SetWriteConnectionSecretToReference(&xpv1.SecretReference{Name: name, Namespace: namespace})
					key = obj
					desired = xpresource.ConnectionSecretFor(obj, cluster.VirtualKey_GroupVersionKind)
					publish = func(ctx context.Context, c client.Client, details managed.ConnectionDetails) (bool, error) {
						return managed.NewAPISecretPublisher(c, scheme).PublishConnection(ctx, obj, details)
					}
				} else {
					keyMeta.Namespace = namespace
					obj := &namespaced.VirtualKey{ObjectMeta: keyMeta}
					obj.SetWriteConnectionSecretToReference(&xpv1.LocalSecretReference{Name: name})
					key = obj
					desired = xpresource.LocalConnectionSecretFor(obj, namespaced.VirtualKey_GroupVersionKind)
					publish = func(ctx context.Context, c client.Client, details managed.ConnectionDetails) (bool, error) {
						return managed.NewAPILocalSecretPublisher(c, scheme).PublishConnection(ctx, obj, details)
					}
				}
				builder := fake.NewClientBuilder().WithScheme(scheme)
				deny := func() error {
					return apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, name, errors.New("denied"))
				}
				switch scenario {
				case "create denied":
					builder.WithInterceptorFuncs(interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
						return deny()
					}})
				case "patch denied":
					builder.WithObjects(desired).WithInterceptorFuncs(interceptor.Funcs{Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
						return deny()
					}})
				case "owned":
					builder.WithObjects(desired)
				case "uncontrolled":
					desired.OwnerReferences = nil
					desired.Type = corev1.SecretTypeOpaque
					builder.WithObjects(desired)
				case "different UID":
					desired.OwnerReferences[0].UID = uuid.NewUUID()
					builder.WithObjects(desired)
				case "immutable":
					immutable := true
					desired.Immutable = &immutable
					builder.WithObjects(desired)
				}
				var kube client.Client = builder.Build()
				if scenario == "no Kubernetes client" {
					kube = nil
				}
				mints := 0
				external := &externalClient{kube: kube, ExternalClient: managed.ExternalClientFns{
					CreateFn: func(ctx context.Context, mg xpresource.Managed) (managed.ExternalCreation, error) {
						mints++
						current := &corev1.Secret{}
						if err := kube.Get(ctx, client.ObjectKeyFromObject(desired), current); err != nil {
							t.Fatalf("mint called before Secret reservation: %v", err)
						}
						if !metav1.IsControlledBy(current, mg) || current.Type != xpresource.SecretTypeConnection || len(current.Data) != 0 {
							t.Fatalf("invalid reservation: %#v", current)
						}
						return managed.ExternalCreation{ConnectionDetails: managed.ConnectionDetails{testCredential: []byte(testMinted)}}, nil
					},
				}}
				ctx := t.Context()
				got, err := external.Create(ctx, key)
				if scenario != "free" && scenario != "owned" {
					if err == nil || mints != 0 {
						t.Fatalf("invalid destination allowed minting: %v, %d calls", err, mints)
					}
					return
				}
				if err != nil || mints != 1 {
					t.Fatalf("valid destination failed to mint: %v, %d calls", err, mints)
				}
				current := &corev1.Secret{}
				if err := kube.Get(ctx, client.ObjectKeyFromObject(desired), current); err != nil || string(current.Data[testCredential]) != testMinted {
					t.Fatalf("credential was not stored before Create returned: %v", err)
				}
				if published, err := publish(ctx, kube, got.ConnectionDetails); err != nil || published {
					t.Fatalf("Crossplane publication was not a no-op: %t, %v", published, err)
				}
			})
		}
	}
}

func TestReadOrDeleteOnlyAdoptsAndRefreshesWithoutCreationFields(t *testing.T) {
	for scope, objects := range map[string][]resource.Terraformed{
		"cluster":    {&cluster.VirtualKey{}, &cluster.Hook{}},
		"namespaced": {&namespaced.VirtualKey{}, &namespaced.Hook{}},
	} {
		for _, obj := range objects {
			kind := obj.GetTerraformResourceType()
			t.Run(scope+"/"+kind, func(t *testing.T) {
				ctx := t.Context()
				obj.SetUID(uuid.NewUUID())
				obj.SetName("adopted")
				policies := xpv1.ManagementPolicies{xpv1.ManagementActionObserve}
				if kind == hookKind {
					policies = append(policies, xpv1.ManagementActionDelete)
				}
				obj.SetManagementPolicies(policies)
				meta.SetExternalName(obj, recordedID)
				flags := &feature.Flags{}
				flags.Enable(feature.EnableBetaManagementPolicies)
				store := NewWorkspaceStore(logging.NewNopLogger(), flags)
				store.DisableCLI()
				t.Cleanup(func() { _ = store.Remove(obj) })

				cfg := config.GetProvider().Resources[kind]
				setup := terraform.Setup{Version: testTerraformVersion, Requirement: terraform.ProviderRequirement{Source: testProviderSource}}
				dir := workspaceDir(obj)
				path := filepath.Join(dir, stateFilename)
				prepare := func() {
					t.Helper()
					if _, err := store.Workspace(ctx, nil, obj, setup, cfg); err != nil {
						t.Fatal(err)
					}
					data, err := os.ReadFile(filepath.Join(dir, mainFilename))
					if err != nil {
						t.Fatal(err)
					}
					var main struct {
						Resource map[string]map[string]map[string]any `json:"resource"`
					}
					if err := json.Unmarshal(data, &main); err != nil {
						t.Fatal(err)
					}
					params := main.Resource[kind][obj.GetName()]
					for attr, schema := range cfg.TerraformResource.Schema {
						if schema.Required && params[attr] == nil {
							t.Errorf("required Terraform argument %q is absent", attr)
						}
					}
				}
				observationField := "enabled"
				imported, refreshed := any(true), any(false)
				if kind == hookKind {
					observationField = "priority"
					imported, refreshed = float64(10), float64(20)
				}
				persistObservation := func(value any) exectest.FakeAction {
					return func() ([]byte, []byte, error) {
						observation := map[string]any{observationField: value}
						if kind == hookKind {
							observation["name"] = meta.GetExternalName(obj)
						} else {
							observation["id"] = meta.GetExternalName(obj)
							observation["name"] = "remote-name"
						}
						attrs, err := json.Marshal(observation)
						if err != nil {
							return nil, nil, err
						}
						state := tfjson.NewStateV4()
						state.Resources = []tfjson.ResourceStateV4{{
							Type:      kind,
							Name:      obj.GetName(),
							Instances: []tfjson.InstanceObjectStateV4{{AttributesRaw: attrs}},
						}}
						return nil, nil, writeJSON(path, state)
					}
				}
				executor := &exectest.FakeExec{CommandScript: []exectest.FakeCommandAction{
					importFixture(t, kind+"."+obj.GetName(), persistObservation(imported)),
					func(command string, args ...string) kexec.Cmd {
						want := []string{terraformApply, "-refresh-only", "-auto-approve", terraformNoInput, terraformNoLock, "-json"}
						if command != "terraform" || !slices.Equal(args, want) {
							t.Fatalf("refresh command = %s %v", command, args)
						}
						return &exectest.FakeCmd{CombinedOutputScript: []exectest.FakeAction{persistObservation(refreshed)}}
					},
				}}
				external := &externalClient{configuration: cfg, executor: executor, ExternalClient: managed.ExternalClientFns{}, managementPoliciesEnabled: true}
				prepare()
				state, err := readState(path)
				if err != nil || state.GetAttributes() != nil {
					t.Fatalf("initial adoption requires empty state: %v", err)
				}
				for _, want := range []any{imported, refreshed} {
					got, err := external.Observe(ctx, obj)
					if err != nil || !got.ResourceExists || !got.ResourceUpToDate {
						t.Fatalf("observation = %#v, %v", got, err)
					}
					observed, err := obj.GetObservation()
					if err != nil || observed[observationField] != want {
						t.Fatalf("observed %s = %v, want %v (%v)", observationField, observed[observationField], want, err)
					}
					prepare()
				}
				if executor.CommandCalls != 2 {
					t.Fatalf("expected one import and one refresh, got %d Terraform calls", executor.CommandCalls)
				}
				if _, err := external.Create(ctx, obj); err == nil {
					t.Error("observe-only resource permitted Create")
				}
				if _, err := external.Update(ctx, obj); err == nil {
					t.Error("observe-only resource permitted Update")
				}
				if !slices.Contains(policies, xpv1.ManagementActionDelete) {
					if _, err := external.Delete(ctx, obj); err == nil {
						t.Error("observe-only resource permitted Delete")
					}
					return
				}
				now := metav1.Now()
				obj.SetDeletionTimestamp(&now)
				if err := store.Remove(obj); err != nil {
					t.Fatal(err)
				}
				prepare()
				executor.CommandScript = append(executor.CommandScript, importFixture(t, kind+"."+obj.GetName(), persistObservation(refreshed)))
				got, err := external.Observe(ctx, obj)
				if err != nil || !got.ResourceExists {
					t.Fatalf("observation after workspace loss = %#v, %v", got, err)
				}
				destroyed := false
				external.ExternalClient = managed.ExternalClientFns{
					DeleteFn: func(context.Context, xpresource.Managed) (managed.ExternalDelete, error) {
						destroyed = true
						return managed.ExternalDelete{}, nil
					},
				}
				if _, err := external.Delete(ctx, obj); err != nil || !destroyed {
					t.Fatalf("Hook deletion after workspace loss failed: %v", err)
				}
			})
		}
	}
}

func TestTerraformObservationDiagnostics(t *testing.T) {
	const token = "fixture-admin-token"
	for _, tc := range []struct {
		name      string
		command   string
		cause     error
		want      string
		cancelCtx bool
	}{
		{"deadline", terraformImport, context.DeadlineExceeded, "import failed: context deadline exceeded", false},
		{"canceled", terraformApply, context.Canceled, "refresh failed: context canceled", true},
		{"gateway", terraformApply, exectest.FakeExitError{Status: 1}, "refresh failed (exit status 1): gateway error", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancelCtx {
				cancel()
			}
			external := &externalClient{
				filter: terraformOutputFilter(terraform.Setup{Configuration: terraform.ProviderConfiguration{"token": token}}),
				executor: &exectest.FakeExec{CommandScript: []exectest.FakeCommandAction{
					func(string, ...string) kexec.Cmd {
						return &exectest.FakeCmd{CombinedOutputScript: []exectest.FakeAction{
							func() ([]byte, []byte, error) {
								return []byte(`{"diagnostic":{"summary":"gateway error","detail":"` + token + ` response-secret"}}`), nil, tc.cause
							},
						}}
					},
				}},
			}
			absent, err := external.runObservation(ctx, t.TempDir(), []string{tc.command})
			if absent || err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "response-secret") {
				t.Fatalf("unexpected observation diagnostic: %v (absent=%t)", err, absent)
			}
			if (errors.Is(tc.cause, context.Canceled) || errors.Is(tc.cause, context.DeadlineExceeded)) && !errors.Is(err, tc.cause) {
				t.Fatalf("context error does not wrap %v: %v", tc.cause, err)
			}
		})
	}
}

type workspaceWithExecutor struct {
	*WorkspaceStore
	executor kexec.Interface
}

func (s workspaceWithExecutor) Workspace(ctx context.Context, secrets resource.SecretClient, tr resource.Terraformed, setup terraform.Setup, cfg *ujconfig.Resource) (*terraform.Workspace, error) {
	dir, err := s.prepare(ctx, secrets, tr, setup, cfg)
	if err != nil {
		return nil, err
	}
	return terraform.NewWorkspace(dir, terraform.WithExecutor(s.executor), terraform.WithFilterFn(terraformOutputFilter(setup))), nil
}

type nopSecretClient struct{}

func (nopSecretClient) GetSecretData(context.Context, *xpv1.SecretReference) (map[string][]byte, error) {
	return nil, nil
}

func (nopSecretClient) GetSecretValue(context.Context, xpv1.SecretKeySelector) ([]byte, error) {
	return nil, nil
}

func TestPreviouslyPausedHookRefreshesWithManagementPoliciesDisabled(t *testing.T) {
	obj := &namespaced.Hook{ObjectMeta: metav1.ObjectMeta{Namespace: testTeamNamespace, Name: "ranker", UID: uuid.NewUUID()}}
	obj.SetManagementPolicies(xpv1.ManagementPolicies{})
	obj.SetConditions(xpv1.Available())
	meta.SetExternalName(obj, recordedID)
	meta.AddAnnotations(obj, map[string]string{hookAdoptAnnotation: "true"})
	dir := workspaceDir(obj)
	store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
	t.Cleanup(func() { _ = store.Remove(obj) })
	executor := &exectest.FakeExec{CommandScript: []exectest.FakeCommandAction{
		func(command string, args ...string) kexec.Cmd {
			want := []string{terraformApply, "-refresh-only", "-auto-approve", terraformNoInput, terraformNoLock, "-json"}
			if command != "terraform" || !slices.Equal(args, want) {
				t.Fatalf("expected refresh, got %s %v", command, args)
			}
			return &exectest.FakeCmd{CombinedOutputScript: []exectest.FakeAction{
				func() ([]byte, []byte, error) {
					state := fixtureState(`{"name":"recorded-id","priority":20,"module":"plugin"}`)
					return nil, nil, writeJSON(filepath.Join(dir, stateFilename), state)
				},
			}}
		},
	}}
	cfg := config.GetProvider().Resources[hookKind]
	upstream := upjet.NewConnector(fake.NewClientBuilder().Build(), workspaceWithExecutor{store, executor},
		func(context.Context, client.Client, xpresource.Managed) (terraform.Setup, error) {
			return terraform.Setup{Version: testTerraformVersion, Requirement: terraform.ProviderRequirement{Source: testProviderSource}}, nil
		}, cfg)
	base, err := upstream.Connect(t.Context(), obj)
	if err != nil {
		t.Fatal(err)
	}
	state, err := readState(filepath.Join(dir, stateFilename))
	if err != nil || !stateMatchesIdentity(state, obj) {
		t.Fatalf("expected the recorded Hook identity in the workspace: %v", err)
	}
	external := &externalClient{ExternalClient: base, managementPoliciesEnabled: false}
	got, err := external.Observe(t.Context(), obj)
	if err != nil || !got.ResourceExists || executor.CommandCalls != 1 {
		t.Fatalf("observation = %#v, %v (%d Terraform calls)", got, err, executor.CommandCalls)
	}
	if policies := obj.GetManagementPolicies(); policies == nil || len(policies) != 0 {
		t.Fatalf("original empty policies were altered: %v", policies)
	}
	if obj.Status.AtProvider.Priority == nil || *obj.Status.AtProvider.Priority != 20 ||
		obj.Spec.ForProvider.Module == nil || *obj.Spec.ForProvider.Module != "plugin" ||
		!got.ResourceLateInitialized || meta.GetExternalName(obj) != recordedID {
		t.Fatalf("observation or late initialization was lost: spec=%#v status=%#v", obj.Spec.ForProvider, obj.Status.AtProvider)
	}
}

func TestHookDeleteWithManagementPoliciesDisabled(t *testing.T) {
	for _, tc := range []struct {
		name                string
		policy              xpv1.DeletionPolicy
		stored              xpv1.ManagementPolicies
		enabled, wantDelete bool
	}{
		{"legacy delete paused", xpv1.DeletionDelete, xpv1.ManagementPolicies{}, false, true},
		{"legacy delete default", xpv1.DeletionDelete, xpv1.ManagementPolicies{xpv1.ManagementActionAll}, false, true},
		{"legacy orphan paused", xpv1.DeletionOrphan, xpv1.ManagementPolicies{}, false, false},
		{"legacy orphan default", xpv1.DeletionOrphan, xpv1.ManagementPolicies{xpv1.ManagementActionAll}, false, false},
		{"observe only enabled", xpv1.DeletionDelete, xpv1.ManagementPolicies{xpv1.ManagementActionObserve}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := &cluster.Hook{ObjectMeta: metav1.ObjectMeta{UID: uuid.NewUUID()}}
			obj.SetDeletionPolicy(tc.policy)
			obj.SetManagementPolicies(tc.stored)
			meta.SetExternalName(obj, recordedID)
			dir := workspaceDir(obj)
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := writeJSON(filepath.Join(dir, stateFilename), fixtureState(`{"name":"recorded-id"}`)); err != nil {
				t.Fatal(err)
			}
			deleted := false
			external := &externalClient{managementPoliciesEnabled: tc.enabled, ExternalClient: managed.ExternalClientFns{
				DeleteFn: func(context.Context, xpresource.Managed) (managed.ExternalDelete, error) {
					deleted = true
					return managed.ExternalDelete{}, nil
				},
			}}
			_, err := external.Delete(t.Context(), obj)
			if (err == nil) != tc.wantDelete || deleted != tc.wantDelete {
				t.Fatalf("Delete called = %t, error = %v, want deletion = %t", deleted, err, tc.wantDelete)
			}
			if !slices.Equal(obj.GetManagementPolicies(), tc.stored) {
				t.Fatalf("stored policies changed: %v", obj.GetManagementPolicies())
			}
		})
	}
}

func TestDeletedNeverCreatedResourceSkipsProviderConfig(t *testing.T) {
	denied := errors.New("namespace is not permitted")
	for _, tc := range []struct {
		name         string
		externalName string
		pending      bool
		deleted      bool
		wantSetup    bool
	}{
		{"deleted without external name", "", false, true, false},
		{"deleted with external name", recordedID, false, true, true},
		{"deleted with pending create", "", true, true, true},
		{"live without external name", "", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := &namespaced.VirtualKey{ObjectMeta: metav1.ObjectMeta{
				Name: "key", Namespace: testTeamANamespace, UID: uuid.NewUUID(),
			}}
			if tc.deleted {
				now := metav1.Now()
				obj.SetDeletionTimestamp(&now)
			}
			if tc.externalName != "" {
				meta.SetExternalName(obj, tc.externalName)
			}
			if tc.pending {
				meta.AddAnnotations(obj, map[string]string{meta.AnnotationKeyExternalCreatePending: "2026-01-01T00:00:00Z"})
			}
			called := false
			setup := func(context.Context, client.Client, xpresource.Managed) (terraform.Setup, error) {
				called = true
				return terraform.Setup{}, denied
			}
			connector := NewConnector(fake.NewClientBuilder().Build(), nil, setup, nil)
			external, err := connector.Connect(t.Context(), obj)
			if called != tc.wantSetup {
				t.Fatalf("setup called = %t, want %t", called, tc.wantSetup)
			}
			if tc.wantSetup {
				if !errors.Is(err, denied) {
					t.Fatalf("Connect error = %v, want %v", err, denied)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			observation, err := external.Observe(t.Context(), obj)
			if err != nil || observation.ResourceExists {
				t.Fatalf("Observe = %+v, %v; want absent resource", observation, err)
			}
		})
	}
}

func assertPreventDestroy(t *testing.T, tr resource.Terraformed, want bool) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(workspaceDir(tr), mainFilename))
	if err != nil {
		t.Fatal(err)
	}
	var main struct {
		Resource map[string]map[string]struct {
			Lifecycle struct {
				PreventDestroy *bool `json:"prevent_destroy"`
			} `json:"lifecycle"`
		} `json:"resource"`
	}
	if err := json.Unmarshal(data, &main); err != nil {
		t.Fatal(err)
	}
	actual := main.Resource[tr.GetTerraformResourceType()][terraformLabel(tr.GetName())].Lifecycle.PreventDestroy
	if actual == nil || *actual != want {
		t.Fatalf("expected prevent_destroy = %t in %s", want, mainFilename)
	}
}

func TestVirtualKeyPublishesOrRevokesAfterCancellation(t *testing.T) {
	writeErr := errors.New("connection Secret write failed")
	revokeErr := errors.New("gateway failed to revoke key")
	for _, tc := range []struct {
		name         string
		cleanupErr   error
		stateID      string
		message      string
		conflictOnce bool
	}{
		{"revoked", nil, recordedID, "newly minted key revoked", false},
		{"revocation failed", revokeErr, recordedID, "manual cleanup may be required", false},
		{"foreign state", nil, "other-key", "does not match the newly minted key", false},
		{"published after conflict", nil, recordedID, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := corev1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			if err := namespaced.SchemeBuilder.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			obj := &namespaced.VirtualKey{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "app", UID: uuid.NewUUID()}}
			obj.SetWriteConnectionSecretToReference(&xpv1.LocalSecretReference{Name: testConnectionName})
			secretAttempts := 0
			kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, target client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if len((&client.PatchOptions{}).ApplyOptions(opts).DryRun) != 0 {
						return nil
					}
					if ctx.Err() != nil {
						t.Fatalf("detached patch inherited canceled context: %v", ctx.Err())
					}
					if _, bounded := ctx.Deadline(); !bounded {
						t.Fatal("detached patch has no deadline")
					}
					if _, isSecret := target.(*corev1.Secret); !isSecret {
						return c.Patch(ctx, target, patch, opts...)
					}
					secretAttempts++
					if !tc.conflictOnce {
						return writeErr
					}
					if secretAttempts == 1 {
						// Advance the stored resourceVersion to cause an optimistic-lock conflict.
						current := &corev1.Secret{}
						if err := c.Get(ctx, client.ObjectKeyFromObject(target), current); err != nil {
							t.Fatal(err)
						}
						meta.AddAnnotations(current, map[string]string{"fixture": "concurrent-write"})
						if err := c.Update(ctx, current); err != nil {
							t.Fatal(err)
						}
					}
					return c.Patch(ctx, target, patch, opts...)
				},
			}).Build()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
			t.Cleanup(func() { _ = store.Remove(obj) })
			setup := terraform.Setup{Version: testTerraformVersion, Requirement: terraform.ProviderRequirement{Source: testProviderSource}}
			cfg := config.GetProvider().Resources[obj.GetTerraformResourceType()]
			executor := &exectest.FakeExec{CommandScript: []exectest.FakeCommandAction{
				func(command string, args ...string) kexec.Cmd {
					if command != "terraform" || len(args) == 0 || args[0] != "destroy" {
						t.Fatalf("expected destroy, got %s %v", command, args)
					}
					assertPreventDestroy(t, obj, false)
					return &exectest.FakeCmd{CombinedOutputScript: []exectest.FakeAction{
						func() ([]byte, []byte, error) { return nil, nil, tc.cleanupErr },
					}}
				},
			}}
			ws, err := (workspaceWithExecutor{store, executor}).Workspace(ctx, nopSecretClient{}, obj, setup, cfg)
			if err != nil {
				t.Fatal(err)
			}
			external := &externalClient{kube: kube, ExternalClient: managed.ExternalClientFns{
				CreateFn: func(_ context.Context, mg xpresource.Managed) (managed.ExternalCreation, error) {
					assertPreventDestroy(t, obj, true)
					if err := writeJSON(filepath.Join(workspaceDir(obj), stateFilename), fixtureState(`{"id":"`+tc.stateID+`"}`)); err != nil {
						t.Fatal(err)
					}
					meta.SetExternalName(mg, recordedID)
					cancel()
					return managed.ExternalCreation{ConnectionDetails: managed.ConnectionDetails{testCredential: []byte(testMinted)}}, nil
				},
				DeleteFn: func(cleanupCtx context.Context, mg xpresource.Managed) (managed.ExternalDelete, error) {
					if cleanupCtx.Err() != nil || meta.GetExternalName(mg) != recordedID {
						t.Fatalf("revocation received an invalid context or key identity: %v", cleanupCtx.Err())
					}
					if _, bounded := cleanupCtx.Deadline(); !bounded {
						t.Fatal("revocation has no deadline")
					}
					return managed.ExternalDelete{}, ws.Destroy(cleanupCtx)
				},
			}}
			got, err := external.Create(ctx, obj)
			if tc.conflictOnce {
				if err != nil || secretAttempts != 2 || executor.CommandCalls != 0 {
					t.Fatalf("publication after conflict: %v (%d attempts, %d revocations)", err, secretAttempts, executor.CommandCalls)
				}
				secret := &corev1.Secret{}
				ref := obj.GetWriteConnectionSecretToReference()
				if err := kube.Get(t.Context(), client.ObjectKey{Namespace: obj.GetNamespace(), Name: ref.Name}, secret); err != nil ||
					string(secret.Data[testCredential]) != testMinted || secret.Annotations["fixture"] != "concurrent-write" {
					t.Fatalf("credential or concurrent metadata was lost: %v", err)
				}
				fresh := &namespaced.VirtualKey{}
				if err := kube.Get(t.Context(), client.ObjectKeyFromObject(obj), fresh); err != nil ||
					meta.GetExternalName(fresh) != recordedID || fresh.Annotations[meta.AnnotationKeyExternalCreateSucceeded] == "" {
					t.Fatalf("detached external-name persistence missing: %v, annotations=%v", err, fresh.Annotations)
				}
				return
			}
			wantCalls := 1
			if tc.stateID != recordedID {
				wantCalls = 0
			}
			if !errors.Is(err, writeErr) || !strings.Contains(err.Error(), tc.message) || len(got.ConnectionDetails) != 0 || executor.CommandCalls != wantCalls {
				t.Fatalf("failed publication = %#v, %v (%d revocations)", got, err, executor.CommandCalls)
			}
			assertPreventDestroy(t, obj, true)
			if meta.WasDeleted(obj) {
				t.Fatal("rollback marked the managed resource for deletion")
			}
		})
	}
}

func TestPublishConflictRejectsReplacedFilledOrDetachedSecret(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, namespaced.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, c client.WithWatch, current *corev1.Secret)
	}{
		{
			name: "recreated with new UID",
			mutate: func(t *testing.T, c client.WithWatch, current *corev1.Secret) {
				if err := c.Delete(t.Context(), current); err != nil {
					t.Fatal(err)
				}
				replacement := current.DeepCopy()
				replacement.ResourceVersion = ""
				replacement.UID = uuid.NewUUID()
				if err := c.Create(t.Context(), replacement); err != nil {
					t.Fatal(err)
				}
				// Advance ResourceVersion past "1" so optimistic lock conflicts like a real apiserver.
				meta.AddAnnotations(replacement, map[string]string{"fixture": "recreated"})
				if err := c.Update(t.Context(), replacement); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "filled with foreign data",
			mutate: func(t *testing.T, c client.WithWatch, current *corev1.Secret) {
				current.Data = map[string][]byte{"existing": []byte("foreign-value")}
				if err := c.Update(t.Context(), current); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "lost controller owner reference",
			mutate: func(t *testing.T, c client.WithWatch, current *corev1.Secret) {
				current.OwnerReferences = nil
				if err := c.Update(t.Context(), current); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := &namespaced.VirtualKey{
				ObjectMeta: metav1.ObjectMeta{Name: "vk-hijack", Namespace: testTeamNamespace, UID: uuid.NewUUID()},
			}
			obj.SetWriteConnectionSecretToReference(&xpv1.LocalSecretReference{Name: "hijack-secret"})
			preReserved := xpresource.LocalConnectionSecretFor(obj, namespaced.VirtualKey_GroupVersionKind)
			preReserved.UID = uuid.NewUUID()
			secretAttempts := 0
			revoked := false
			kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj, preReserved).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, target client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if len((&client.PatchOptions{}).ApplyOptions(opts).DryRun) != 0 {
						return nil
					}
					if _, isSecret := target.(*corev1.Secret); !isSecret {
						return c.Patch(ctx, target, patch, opts...)
					}
					secretAttempts++
					if secretAttempts == 1 {
						current := &corev1.Secret{}
						if err := c.Get(ctx, client.ObjectKeyFromObject(target), current); err != nil {
							t.Fatal(err)
						}
						tc.mutate(t, c, current)
					}
					return c.Patch(ctx, target, patch, opts...)
				},
			}).Build()
			store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
			t.Cleanup(func() { _ = store.Remove(obj) })
			dir := prepareWorkspaceFixture(t, store, obj, nopSecretClient{})
			external := &externalClient{kube: kube, store: store, managementPoliciesEnabled: true, ExternalClient: managed.ExternalClientFns{
				CreateFn: func(_ context.Context, mg xpresource.Managed) (managed.ExternalCreation, error) {
					if err := writeJSON(filepath.Join(dir, stateFilename), fixtureState(`{"id":"vk-revoked"}`)); err != nil {
						t.Fatal(err)
					}
					meta.SetExternalName(mg, "vk-revoked")
					return managed.ExternalCreation{ConnectionDetails: managed.ConnectionDetails{testCredential: []byte(testMinted)}}, nil
				},
				DeleteFn: func(_ context.Context, _ xpresource.Managed) (managed.ExternalDelete, error) {
					revoked = true
					return managed.ExternalDelete{}, nil
				},
			}}
			if _, err := external.Create(t.Context(), obj); err == nil {
				t.Fatal("expected publication refusal when reserved Secret changed")
			}
			if !revoked {
				t.Fatal("expected minted key to be revoked after publication refusal")
			}
			secret := &corev1.Secret{}
			if err := kube.Get(t.Context(), client.ObjectKey{Namespace: testTeamNamespace, Name: "hijack-secret"}, secret); err != nil {
				t.Fatal(err)
			}
			if string(secret.Data[testCredential]) == testMinted {
				t.Fatal("minted token was written into changed Secret")
			}
		})
	}
}

func TestWorkspaceRedactsHookAndConfigMixedTemplateSecrets(t *testing.T) {
	mixed := `{"a":"$${x}","b":"${y}"}`
	for _, tc := range []struct {
		name string
		obj  resource.Terraformed
		kind string
		ref  xpv1.SecretReference
	}{
		{
			name: "Hook",
			kind: hookKind,
			ref:  xpv1.SecretReference{Namespace: testTeamNamespace, Name: "hook-settings"},
			obj: &namespaced.Hook{
				ObjectMeta: metav1.ObjectMeta{Name: "h-redact", Namespace: testTeamNamespace, UID: uuid.NewUUID()},
				Spec: namespaced.HookSpec{
					ForProvider: namespaced.HookParameters{
						SettingsSecretRef: &xpv1.LocalSecretKeySelector{
							LocalSecretReference: xpv1.LocalSecretReference{Name: "hook-settings"},
							Key:                  settingsAttribute,
						},
					},
				},
			},
		},
		{
			name: "Config",
			kind: configKind,
			ref:  xpv1.SecretReference{Namespace: testTeamNamespace, Name: "cfg-doc"},
			obj: &namespaced.Config{
				ObjectMeta: metav1.ObjectMeta{Name: "c-redact", Namespace: testTeamNamespace, UID: uuid.NewUUID()},
				Spec: namespaced.ConfigSpec{
					ForProvider: namespaced.ConfigParameters{
						DocumentSecretRef: &xpv1.LocalSecretKeySelector{
							LocalSecretReference: xpv1.LocalSecretReference{Name: "cfg-doc"},
							Key:                  "document",
						},
					},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
			t.Cleanup(func() { _ = store.Remove(tc.obj) })
			secrets := workspaceSecretFixture{
				ref:  tc.ref,
				data: map[string][]byte{"settings": []byte(mixed), "document": []byte(mixed)},
			}
			cfg := config.GetProviderNamespaced().Resources[tc.kind]
			_, extraSecrets, err := store.prepareWithSecrets(t.Context(), secrets, tc.obj, fixtureSetup(), cfg)
			if err != nil {
				t.Fatalf("prepareWithSecrets failed: %v", err)
			}
			filtered := terraformOutputFilter(fixtureSetup(), extraSecrets...)("echoed raw: " + mixed)
			if strings.Contains(filtered, mixed) {
				t.Fatalf("production filter leaked mixed template secret: %q", filtered)
			}
		})
	}
}

type workspaceSecretFixture struct {
	ref  xpv1.SecretReference
	data map[string][]byte
}

func (s workspaceSecretFixture) GetSecretData(_ context.Context, ref *xpv1.SecretReference) (map[string][]byte, error) {
	if *ref != s.ref {
		return nil, errors.New("unexpected connection Secret reference")
	}
	return s.data, nil
}

func (s workspaceSecretFixture) GetSecretValue(_ context.Context, sel xpv1.SecretKeySelector) ([]byte, error) {
	if sel.SecretReference != s.ref {
		return nil, errors.New("unexpected sensitive input Secret reference")
	}
	return s.data[sel.Key], nil
}

// fixtureSetup carries an admin token, which keys applied-input digests.
func fixtureSetup() terraform.Setup {
	return terraform.Setup{
		Requirement:   terraform.ProviderRequirement{Source: testProviderSource},
		Configuration: terraform.ProviderConfiguration{credentialToken: testAdminToken},
	}
}

func prepareWorkspaceFixture(t *testing.T, store *WorkspaceStore, obj resource.Terraformed, secrets resource.SecretClient) string {
	t.Helper()
	cfg := config.GetProvider().Resources[obj.GetTerraformResourceType()]
	dir, err := store.prepare(t.Context(), secrets, obj, fixtureSetup(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func workspaceAttributes(t *testing.T, dir string) map[string]any {
	t.Helper()
	state, err := readState(filepath.Join(dir, stateFilename))
	if err != nil {
		t.Fatal(err)
	}
	var attrs map[string]any
	if err := json.Unmarshal(state.GetAttributes(), &attrs); err != nil {
		t.Fatal(err)
	}
	return attrs
}

func TestWorkspaceReconstructsLegacySigV4Credentials(t *testing.T) {
	ref := xpv1.SecretReference{Name: "legacy-connection", Namespace: "legacy-team"}
	legacyCluster := &cluster.VirtualKey{}
	legacyCluster.SetWriteConnectionSecretToReference(&ref)
	legacyLocal := &namespaced.VirtualKey{ObjectMeta: metav1.ObjectMeta{Namespace: ref.Namespace}}
	legacyLocal.SetWriteConnectionSecretToReference(&xpv1.LocalSecretReference{Name: ref.Name})
	for _, obj := range []resource.Terraformed{legacyCluster, legacyLocal} {
		obj.SetName("legacy-key")
		obj.SetUID(uuid.NewUUID())
		meta.SetExternalName(obj, recordedID)
		store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
		t.Cleanup(func() { _ = store.Remove(obj) })
		secrets := workspaceSecretFixture{ref: ref, data: map[string][]byte{
			"attribute." + legacyAWSAccessKey: []byte("legacy-public"),
			"attribute." + legacyAWSSecretKey: []byte("legacy-secret"),
		}}
		attrs := workspaceAttributes(t, prepareWorkspaceFixture(t, store, obj, secrets))
		if attrs[issuedPublicID] != "legacy-public" || attrs[issuedSecret] != "legacy-secret" || attrs["issue"] != "sigv4" {
			t.Fatalf("legacy SigV4 credentials were not reconstructed for %T", obj)
		}
	}
}

func TestWorkspaceRecoversLegacySigV4SecretWithPublicIDInStatus(t *testing.T) {
	ref := xpv1.SecretReference{Name: "partial-connection", Namespace: "partial-team"}
	publicID := "AKIAEXAMPLE"
	const secret = "partial-legacy-secret"
	obj := &cluster.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: "partial-key", UID: uuid.NewUUID()}}
	obj.Status.AtProvider.IssuedPublicID = &publicID
	obj.SetWriteConnectionSecretToReference(&ref)
	meta.SetExternalName(obj, recordedID)
	store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
	t.Cleanup(func() { _ = store.Remove(obj) })
	secrets := workspaceSecretFixture{ref: ref, data: map[string][]byte{
		"attribute." + legacyAWSSecretKey: []byte(secret),
	}}
	attrs := workspaceAttributes(t, prepareWorkspaceFixture(t, store, obj, secrets))
	if attrs[issuedPublicID] != publicID || attrs[issuedSecret] != secret || attrs["issue"] != "sigv4" {
		t.Fatal("partial SigV4 migration did not preserve the credentials and issue mode")
	}
	if _, exists := attrs[legacyAWSSecretKey]; exists {
		t.Fatal("reconstructed state retained the legacy key")
	}
}

func TestWorkspaceMarksSensitiveInputWithoutAppliedDigest(t *testing.T) {
	const inputKey = "current"
	const desired = `{"rotated":true}`
	ref := xpv1.SecretReference{Name: "upgrade-input", Namespace: "upgrade-team"}
	clusterRef := &xpv1.SecretKeySelector{SecretReference: ref, Key: inputKey}
	localRef := &xpv1.LocalSecretKeySelector{LocalSecretReference: xpv1.LocalSecretReference{Name: ref.Name}, Key: inputKey}
	clusterConfig, localConfig := &cluster.Config{}, &namespaced.Config{}
	clusterHook, localHook := &cluster.Hook{}, &namespaced.Hook{}
	clusterConfig.Spec.ForProvider.DocumentSecretRef = clusterRef
	localConfig.Spec.ForProvider.DocumentSecretRef = localRef
	clusterHook.Spec.ForProvider.SettingsSecretRef = clusterRef
	localHook.Spec.ForProvider.SettingsSecretRef = localRef
	localConfig.SetNamespace(ref.Namespace)
	localHook.SetNamespace(ref.Namespace)
	for _, tc := range []struct {
		name     string
		obj      resource.Terraformed
		provider *ujconfig.Provider
	}{
		{"cluster config", clusterConfig, config.GetProvider()},
		{"namespaced config", localConfig, config.GetProviderNamespaced()},
		{"cluster hook", clusterHook, config.GetProvider()},
		{"namespaced hook", localHook, config.GetProviderNamespaced()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind := tc.obj.GetTerraformResourceType()
			externalName := configExternalName
			if kind == hookKind {
				externalName = recordedID
				if ns := tc.obj.GetNamespace(); ns != "" {
					externalName = ns + "." + recordedID
				}
			}
			tc.obj.SetName(externalName)
			tc.obj.SetUID(uuid.NewUUID())
			meta.SetExternalName(tc.obj, externalName)
			store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
			t.Cleanup(func() { _ = store.Remove(tc.obj) })
			secrets := workspaceSecretFixture{ref: ref, data: map[string][]byte{inputKey: []byte(desired)}}
			setup := fixtureSetup()
			cfg := tc.provider.Resources[kind]
			dir, err := store.prepare(t.Context(), secrets, tc.obj, setup, cfg)
			if err != nil {
				t.Fatal(err)
			}
			attribute := sensitiveInputAttribute(kind)
			if got := workspaceAttributes(t, dir)[attribute]; got != sensitiveRotationSentinel(desired) {
				t.Fatal("reconstructed state did not mark the unverified input as drifted")
			}
			if err := store.Remove(tc.obj); err != nil {
				t.Fatal(err)
			}
			meta.AddAnnotations(tc.obj, map[string]string{appliedSensitiveDigestAnnotation: sensitiveDigest(sensitiveDigestKey(setup), desired)})
			dir, err = store.prepare(t.Context(), secrets, tc.obj, setup, cfg)
			if err != nil {
				t.Fatal(err)
			}
			if got := workspaceAttributes(t, dir)[attribute]; got != desired {
				t.Fatal("reconstructed state did not preserve the verified input")
			}
		})
	}
}

func TestWorkspacePreservesPendingSensitiveRotation(t *testing.T) {
	ref := xpv1.SecretReference{Name: "sensitive-input", Namespace: "rotation-team"}
	const inputKey = "value"
	configObj := &cluster.Config{}
	configObj.Spec.ForProvider.DocumentSecretRef = &xpv1.SecretKeySelector{SecretReference: ref, Key: inputKey}
	hookObj := &namespaced.Hook{ObjectMeta: metav1.ObjectMeta{Namespace: ref.Namespace}}
	hookObj.Spec.ForProvider.SettingsSecretRef = &xpv1.LocalSecretKeySelector{
		LocalSecretReference: xpv1.LocalSecretReference{Name: ref.Name}, Key: inputKey,
	}

	for _, tc := range []struct {
		obj                     resource.Terraformed
		attribute, externalName string
	}{
		{configObj, documentAttribute, configExternalName},
		{hookObj, settingsAttribute, "rotating-hook"},
	} {
		t.Run(tc.attribute, func(t *testing.T) {
			obj := tc.obj
			obj.SetName("rotation")
			obj.SetUID(uuid.NewUUID())
			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{cluster.AddToScheme, namespaced.AddToScheme} {
				if err := add(scheme); err != nil {
					t.Fatal(err)
				}
			}
			kube := fake.NewClientBuilder().WithScheme(scheme).Build()
			if err := kube.Create(t.Context(), obj); err != nil {
				t.Fatal(err)
			}
			store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
			t.Cleanup(func() { _ = store.Remove(obj) })
			const oldValue = `{"old":"$${v} %%{literal}"}`
			const newValue = "{}"
			secrets := workspaceSecretFixture{ref: ref, data: map[string][]byte{inputKey: []byte(oldValue)}}
			prepareWorkspaceFixture(t, store, obj, secrets)
			key := sensitiveDigestKey(fixtureSetup())
			external := &externalClient{kube: kube, digestKey: key, ExternalClient: managed.ExternalClientFns{
				CreateFn: func(context.Context, xpresource.Managed) (managed.ExternalCreation, error) {
					return managed.ExternalCreation{}, nil
				},
				UpdateFn: func(context.Context, xpresource.Managed) (managed.ExternalUpdate, error) {
					return managed.ExternalUpdate{}, nil
				},
			}}
			if _, err := external.Create(t.Context(), obj); err != nil {
				t.Fatal(err)
			}
			fresh := obj.DeepCopyObject().(resource.Terraformed)
			if err := kube.Get(t.Context(), client.ObjectKeyFromObject(obj), fresh); err != nil {
				t.Fatal(err)
			}
			if got := fresh.GetAnnotations()[appliedSensitiveDigestAnnotation]; got != sensitiveDigest(key, oldValue) ||
				obj.GetAnnotations()[appliedSensitiveDigestAnnotation] != got {
				t.Fatal("creation did not record the digest of the applied input")
			}
			if err := store.Remove(obj); err != nil {
				t.Fatal(err)
			}
			ext := tc.externalName
			if fresh.GetTerraformResourceType() == hookKind && fresh.GetNamespace() != "" {
				ext = fresh.GetNamespace() + "." + ext
			}
			meta.SetExternalName(fresh, ext)
			secrets.data[inputKey] = []byte(newValue)
			dir := prepareWorkspaceFixture(t, store, fresh, secrets)
			if value, ok := workspaceAttributes(t, dir)[tc.attribute].(string); !ok || value == newValue {
				t.Fatal("reconstructed state concealed the pending Secret rotation")
			}
			if _, err := external.Update(t.Context(), fresh); err != nil {
				t.Fatal(err)
			}
			if err := kube.Get(t.Context(), client.ObjectKeyFromObject(obj), fresh); err != nil {
				t.Fatal(err)
			}
			if fresh.GetAnnotations()[appliedSensitiveDigestAnnotation] != sensitiveDigest(key, newValue) {
				t.Fatal("update did not persist the rotated input digest")
			}
		})
	}
}

func TestWorkspaceForProviderZeroValuesOverrideInitProvider(t *testing.T) {
	yes, no := true, false
	zero, ten := float64(0), float64(10)
	key := &cluster.VirtualKey{}
	key.Spec.ForProvider.Enabled = &no
	key.Spec.InitProvider.Enabled = &yes
	hook := &namespaced.Hook{}
	hook.Spec.ForProvider.Global = &no
	hook.Spec.ForProvider.Priority = &zero
	hook.Spec.InitProvider.Global = &yes
	hook.Spec.InitProvider.Priority = &ten
	flags := &feature.Flags{}
	flags.Enable(feature.EnableBetaManagementPolicies)
	store := NewWorkspaceStore(logging.NewNopLogger(), flags)
	for _, tc := range []struct {
		obj  resource.Terraformed
		want map[string]any
	}{
		{key, map[string]any{"enabled": false}},
		{hook, map[string]any{"global": false, "priority": float64(0)}},
	} {
		tc.obj.SetName("explicit-zero")
		tc.obj.SetUID(uuid.NewUUID())
		t.Cleanup(func() { _ = store.Remove(tc.obj) })
		dir := prepareWorkspaceFixture(t, store, tc.obj, nopSecretClient{})
		data, err := os.ReadFile(filepath.Join(dir, mainFilename))
		if err != nil {
			t.Fatal(err)
		}
		var main struct {
			Resource map[string]map[string]map[string]any `json:"resource"`
		}
		if err := json.Unmarshal(data, &main); err != nil {
			t.Fatal(err)
		}
		for attr, want := range tc.want {
			if got := main.Resource[tc.obj.GetTerraformResourceType()][tc.obj.GetName()][attr]; got != want {
				t.Errorf("%T %s = %#v, want %#v", tc.obj, attr, got, want)
			}
		}
	}
	if !*key.Spec.InitProvider.Enabled || !*hook.Spec.InitProvider.Global || *hook.Spec.InitProvider.Priority != ten {
		t.Fatal("workspace preparation modified the original initProvider")
	}
}

func TestTerraformInitDiagnostic(t *testing.T) {
	const token = "init-fixture-secret"
	const path = "/private/fixture-mirror"
	run := func(_ context.Context, _ string, upgrade bool) ([]byte, error) {
		if upgrade {
			t.Fatal("initial terraform init unexpectedly requested -upgrade")
		}
		output := "provider was not found in any of the search locations: " + path + " " + token
		return []byte(output), exectest.FakeExitError{Status: 1}
	}
	err := initialize(t.Context(), run, t.TempDir(), "fixture-version")
	if err == nil || !strings.Contains(err.Error(), "provider plugin or filesystem mirror") ||
		strings.Contains(err.Error(), token) || strings.Contains(err.Error(), path) {
		t.Fatalf("unexpected init diagnostic: %v", err)
	}
}

func TestTerraformInitLaunchDiagnostic(t *testing.T) {
	const path = "/private/init-launch-fixture"
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"missing binary", kexec.ErrExecutableNotFound, "terraform executable not found"},
		{"missing path", &os.PathError{Op: "fork/exec", Path: path, Err: os.ErrNotExist}, "terraform executable not found"},
		{"permission denied", &os.PathError{Op: "fork/exec", Path: path, Err: os.ErrPermission}, "terraform executable permission denied"},
		{"timeout", context.DeadlineExceeded, "terraform init timed out"},
		{"cancellation", context.Canceled, "terraform init canceled"},
		{"unknown launch error", errors.New(path), "could not launch terraform executable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(context.Context, string, bool) ([]byte, error) { return nil, tc.err }
			err := initialize(t.Context(), run, t.TempDir(), "fixture-version")
			if err == nil || !strings.HasSuffix(err.Error(), tc.want) || strings.Contains(err.Error(), path) {
				t.Fatalf("unexpected init launch diagnostic: %v", err)
			}
		})
	}
}

func TestSeedWorkspaceStateRemovesPartialStateOnFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, stateFilename)
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	obj := &cluster.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: "partial-state-key", UID: uuid.NewUUID()}}
	meta.SetExternalName(obj, recordedID)
	cfg := config.GetProvider().Resources[virtualKeyKind]
	setup := terraform.Setup{Requirement: terraform.ProviderRequirement{Source: testProviderSource}}
	producer, err := terraform.NewFileProducer(t.Context(), nopSecretClient{}, dir, obj, setup, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := seedWorkspaceState(t.Context(), path, recordedID, producer); err == nil {
		t.Fatal("expected EnsureTFState failure on corrupt state file")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt state file was not removed after failure: %v", err)
	}
	if err := prepareState(t.Context(), producer, producer.Resource); err != nil {
		t.Fatalf("subsequent prepareState failed after cleanup: %v", err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareState(t.Context(), producer, producer.Resource); err != nil {
		t.Fatalf("prepareState failed to recover pre-existing corrupt state: %v", err)
	}
	if state, err := readState(path); err != nil || stateIdentity(state, virtualKeyKind) != recordedID {
		t.Fatalf("rebuilt state missing identity after corrupt reset: err=%v id=%q", err, stateIdentity(state, virtualKeyKind))
	}
}

func TestObserveLateInitializeAdoptsMissingSpecFields(t *testing.T) {
	obj := &cluster.Hook{ObjectMeta: metav1.ObjectMeta{Name: "late-init-hook", UID: uuid.NewUUID()}}
	obj.SetManagementPolicies(xpv1.ManagementPolicies{xpv1.ManagementActionObserve, xpv1.ManagementActionLateInitialize})
	meta.SetExternalName(obj, recordedID)
	external := &externalClient{configuration: config.GetProvider().Resources[hookKind], managementPoliciesEnabled: true}
	got, err := external.importedObservation(obj, []byte(`{"name":"recorded-id","module":"audit-plugin","kind":"tap","priority":7}`))
	if err != nil {
		t.Fatal(err)
	}
	if !got.ResourceExists || !got.ResourceUpToDate || !got.ResourceLateInitialized {
		t.Fatalf("expected ResourceLateInitialized=true, got %+v", got)
	}
	if obj.Spec.ForProvider.Module == nil || *obj.Spec.ForProvider.Module != "audit-plugin" {
		t.Fatalf("expected module late-initialized to audit-plugin, got %v", obj.Spec.ForProvider.Module)
	}
}

func TestInitializeRerunsOnProviderSourceChange(t *testing.T) {
	dir := t.TempDir()
	var calls []bool
	run := func(_ context.Context, _ string, upgrade bool) ([]byte, error) {
		calls = append(calls, upgrade)
		return nil, nil
	}
	firstKey := "registry.example/one/busbar\n1.6.0"
	secondKey := "registry.example/two/busbar\n1.6.0"
	if err := initialize(t.Context(), run, dir, firstKey); err != nil {
		t.Fatal(err)
	}
	if err := initialize(t.Context(), run, dir, firstKey); err != nil {
		t.Fatal(err)
	}
	if err := initialize(t.Context(), run, dir, secondKey); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []bool{false, true}) {
		t.Fatalf("init calls = %v, want [false true]", calls)
	}
}

func TestPrepareStatePreservesCorruptStateErrorWithoutExternalName(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, stateFilename)
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	obj := &cluster.VirtualKey{ObjectMeta: metav1.ObjectMeta{Name: "unrecorded-key", UID: uuid.NewUUID()}}
	cfg := config.GetProvider().Resources[virtualKeyKind]
	setup := terraform.Setup{Requirement: terraform.ProviderRequirement{Source: testProviderSource}}
	producer, err := terraform.NewFileProducer(t.Context(), nopSecretClient{}, dir, obj, setup, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := prepareState(t.Context(), producer, producer.Resource); !errors.Is(err, errCorruptTerraformState) {
		t.Fatalf("expected errCorruptTerraformState without external-name, got %v", err)
	}
}

func TestNamespacedHookExternalNamePreventsCrossNamespaceAdoption(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := namespaced.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).Build()
	hook := &namespaced.Hook{ObjectMeta: metav1.ObjectMeta{Name: testAuditHook, Namespace: "ns1", UID: uuid.NewUUID()}}
	if err := kube.Create(t.Context(), hook); err != nil {
		t.Fatal(err)
	}
	if err := NewNamespacedHookExternalName(kube).Initialize(t.Context(), hook); err != nil {
		t.Fatal(err)
	}
	if got := meta.GetExternalName(hook); got != "ns1.audit" {
		t.Fatalf("initialized external-name = %q, want ns1.audit", got)
	}

	// A Hook in a sibling prefix namespace ("team" vs "team-a") attempting to claim
	// "team-a.audit" or "team-a-audit" without explicit opt-in must be refused.
	for _, attempt := range []struct {
		ns, externalName string
	}{
		{"ns2", "ns1.audit"},
		{testTeamNamespace, "team-a.audit"},
		{testTeamNamespace, "team-a-audit"},
	} {
		dir := t.TempDir()
		foreign := &namespaced.Hook{ObjectMeta: metav1.ObjectMeta{Name: testAuditHook, Namespace: attempt.ns, UID: uuid.NewUUID()}}
		meta.SetExternalName(foreign, attempt.externalName)
		cfg := config.GetProvider().Resources[hookKind]
		setup := terraform.Setup{Requirement: terraform.ProviderRequirement{Source: testProviderSource}}
		producer, err := terraform.NewFileProducer(t.Context(), nopSecretClient{}, dir, foreign, setup, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := prepareState(t.Context(), producer, producer.Resource); err == nil || !strings.Contains(err.Error(), "adopt-existing-hook") {
			t.Fatalf("prepareState(%s -> %s) = %v, want adoption guard error", attempt.ns, attempt.externalName, err)
		}
	}

	// Pre-upgrade hooks that already succeeded create or were implicitly observed Ready keep working across upgrades.
	for _, tc := range []struct {
		legacyName string
		readyOnly  bool
	}{
		{testAuditHook, false},
		{"ns1-audit", false},
		{testAuditHook, true},
	} {
		legacy := &namespaced.Hook{ObjectMeta: metav1.ObjectMeta{Name: testAuditHook, Namespace: "ns1", UID: uuid.NewUUID()}}
		meta.SetExternalName(legacy, tc.legacyName)
		if tc.readyOnly {
			legacy.SetConditions(xpv1.Available())
		} else {
			meta.AddAnnotations(legacy, map[string]string{meta.AnnotationKeyExternalCreateSucceeded: "2026-01-01T00:00:00Z"})
		}
		cfg := config.GetProvider().Resources[hookKind]
		setup := terraform.Setup{Requirement: terraform.ProviderRequirement{Source: testProviderSource}}
		producer, err := terraform.NewFileProducer(t.Context(), nopSecretClient{}, t.TempDir(), legacy, setup, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := prepareState(t.Context(), producer, producer.Resource); err != nil {
			t.Fatalf("prepareState for upgraded hook (%q, readyOnly=%t) failed: %v", tc.legacyName, tc.readyOnly, err)
		}
	}

	// Explicit opt-in annotation allows intentional adoption.
	dir := t.TempDir()
	foreign := &namespaced.Hook{ObjectMeta: metav1.ObjectMeta{Name: testAuditHook, Namespace: "ns2", UID: uuid.NewUUID()}}
	meta.SetExternalName(foreign, "ns1.audit")
	cfg := config.GetProvider().Resources[hookKind]
	setup := terraform.Setup{Requirement: terraform.ProviderRequirement{Source: testProviderSource}}
	producer, err := terraform.NewFileProducer(t.Context(), nopSecretClient{}, dir, foreign, setup, cfg)
	if err != nil {
		t.Fatal(err)
	}
	meta.AddAnnotations(foreign, map[string]string{hookAdoptAnnotation: "true"})
	if err := prepareState(t.Context(), producer, producer.Resource); err != nil {
		t.Fatalf("prepareState with explicit opt-in failed: %v", err)
	}
}

func TestDeletedNeverCreatedHookSkipsProviderConfig(t *testing.T) {
	now := metav1.Now()
	hook := &namespaced.Hook{ObjectMeta: metav1.ObjectMeta{
		Name: testAuditHook, Namespace: testTeamANamespace, UID: uuid.NewUUID(), DeletionTimestamp: &now,
	}}
	// NameAsExternalName/NamespacedHookExternalName populates external-name before first Connect.
	meta.SetExternalName(hook, "team-a.audit")
	called := false
	setup := func(context.Context, client.Client, xpresource.Managed) (terraform.Setup, error) {
		called = true
		return terraform.Setup{}, errors.New("should not resolve ProviderConfig")
	}
	connector := NewConnector(fake.NewClientBuilder().Build(), nil, setup, nil)
	external, err := connector.Connect(t.Context(), hook)
	if err != nil || called {
		t.Fatalf("Connect = (%v, %v), called=%t; want NopClient without setup", external, err, called)
	}
	obs, err := external.Observe(t.Context(), hook)
	if err != nil || obs.ResourceExists {
		t.Fatalf("Observe = (%+v, %v); want absent", obs, err)
	}

	// An existing Hook found by Observe (with Ready or AtProvider state) must resolve ProviderConfig for deletion even without create annotations.
	observedName := "team-a.audit"
	observed := &namespaced.Hook{
		ObjectMeta: metav1.ObjectMeta{Name: testAuditHook, Namespace: testTeamANamespace, UID: uuid.NewUUID(), DeletionTimestamp: &now},
		Status:     namespaced.HookStatus{AtProvider: namespaced.HookObservation{ID: &observedName}},
	}
	meta.SetExternalName(observed, observedName)
	called = false
	if _, err := connector.Connect(t.Context(), observed); err == nil || !called {
		t.Fatalf("Connect after gateway observation = %v, called=%t; want setup called", err, called)
	}

	// Once a create succeeded, deletion must resolve ProviderConfig.
	meta.AddAnnotations(hook, map[string]string{meta.AnnotationKeyExternalCreateSucceeded: "2026-01-01T00:00:00Z"})
	called = false
	if _, err := connector.Connect(t.Context(), hook); err == nil || !called {
		t.Fatalf("Connect after create succeeded = %v, called=%t; want setup called", err, called)
	}
}

func TestVirtualKeyCreateApplyDetachesFromCallerCancellation(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	key := &namespaced.VirtualKey{
		ObjectMeta: metav1.ObjectMeta{Name: "k1", Namespace: "team-a", UID: uuid.NewUUID()},
	}
	key.SetWriteConnectionSecretToReference(&xpv1.LocalSecretReference{Name: "k1-secret"})
	kube := fake.NewClientBuilder().WithScheme(scheme).Build()
	ctx, cancel := context.WithCancel(t.Context())
	var createCtxErr error
	var hasDeadline bool
	external := &externalClient{
		kube:                      kube,
		managementPoliciesEnabled: true,
		ExternalClient: managed.ExternalClientFns{
			CreateFn: func(c context.Context, _ xpresource.Managed) (managed.ExternalCreation, error) {
				cancel()
				createCtxErr = c.Err()
				_, hasDeadline = c.Deadline()
				return managed.ExternalCreation{
					ConnectionDetails: managed.ConnectionDetails{"token": []byte("vk_secret")},
				}, nil
			},
		},
	}
	if _, err := external.Create(ctx, key); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if createCtxErr != nil {
		t.Fatalf("Create apply context was cancelled with caller context: %v", createCtxErr)
	}
	if !hasDeadline {
		t.Fatal("Create apply context must carry a bounded timeout")
	}
}

func TestDeletingInterruptedCreatePreservesAndDeletesMintedKey(t *testing.T) {
	now := metav1.Now()
	obj := &cluster.VirtualKey{ObjectMeta: metav1.ObjectMeta{
		Name: testAppName, UID: uuid.NewUUID(), DeletionTimestamp: &now,
		Annotations: map[string]string{meta.AnnotationKeyExternalCreatePending: "2026-01-01T00:00:00Z"},
	}}
	store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
	store.DisableCLI()
	t.Cleanup(func() { _ = store.Remove(obj) })
	dir := workspaceDir(obj)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, stateFilename)
	if err := writeJSON(path, fixtureState(`{"id":"vk_interrupted"}`)); err != nil {
		t.Fatal(err)
	}
	cfg := config.GetProvider().Resources[obj.GetTerraformResourceType()]
	setup := terraform.Setup{Requirement: terraform.ProviderRequirement{Source: testProviderSource}}
	if _, err := store.Workspace(t.Context(), nil, obj, setup, cfg); err != nil {
		t.Fatal(err)
	}
	state, err := readState(path)
	if err != nil || stateIdentity(state, obj.GetTerraformResourceType()) != "vk_interrupted" {
		t.Fatalf("prepared identity = %q (%v), want vk_interrupted", stateIdentity(state, obj.GetTerraformResourceType()), err)
	}
	deleted := false
	external := &externalClient{ExternalClient: managed.ExternalClientFns{
		DeleteFn: func(context.Context, xpresource.Managed) (managed.ExternalDelete, error) {
			deleted = true
			return managed.ExternalDelete{}, nil
		},
	}}
	obs, err := external.Observe(t.Context(), obj)
	if err != nil || !obs.ResourceExists {
		t.Fatalf("Observe = (%+v, %v); want ResourceExists=true", obs, err)
	}
	if _, err := external.Delete(t.Context(), obj); err != nil {
		t.Fatal(err)
	}
	if !deleted {
		t.Fatal("Delete did not destroy state-recorded key from interrupted create")
	}
}

func TestTerraformOutputFilterStripsSnippetAndRedactsMultilineAndInputs(t *testing.T) {
	pem := "-----BEGIN PRIVATE KEY-----\nLINE1\\A\"B<C>&D\n-----END PRIVATE KEY-----"
	settings := `{"api_key":"sk-live-secret","tag":"a&b"}`
	setup := terraform.Setup{
		Configuration: terraform.ProviderConfiguration{
			"token":          "admin-tok",
			"client_key_pem": pem,
		},
	}
	filter := terraformOutputFilter(setup, settings)

	// 1. JSON diagnostic with diagnostic.snippet quoting single-line main.tf.json.
	diagLine := `{"@level":"error","diagnostic":{"severity":"error","summary":"rejected","snippet":{"code":"{\"resource\":{\"busbar_hook\":{\"h\":{\"settings\":\"{\\\"api_key\\\":\\\"sk-live-secret\\\"}\"}}}}"}}}`
	filtered := filter(diagLine)
	if strings.Contains(filtered, "snippet") || strings.Contains(filtered, "sk-live-secret") {
		t.Fatalf("diagnostic snippet or sensitive input leaked: %s", filtered)
	}

	// 2. Multi-line PEM encoded at 1-level and 2-level JSON strings (HTML-escaped and raw).
	lvl1 := jsonStringInner(pem, true)
	lvl2 := jsonStringInner(lvl1, false)
	rawLine := fmt.Sprintf("raw=%s lvl1=%s lvl2=%s settings=%s", pem, lvl1, lvl2, jsonStringInner(settings, true))
	redacted := filter(rawLine)
	for _, leaked := range []string{"BEGIN PRIVATE KEY", "LINE1", "sk-live-secret"} {
		if strings.Contains(redacted, leaked) {
			t.Fatalf("secret fragment %q leaked in %q", leaked, redacted)
		}
	}
}

func TestInitOnlySensitiveSecretSkipsRotationSentinel(t *testing.T) {
	flags := &feature.Flags{}
	flags.Enable(feature.EnableBetaManagementPolicies)
	store := NewWorkspaceStore(logging.NewNopLogger(), flags)
	hook := &namespaced.Hook{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "init-only", UID: uuid.NewUUID()},
		Spec: namespaced.HookSpec{
			InitProvider: namespaced.HookInitParameters{
				SettingsSecretRef: &xpv1.LocalSecretKeySelector{
					LocalSecretReference: xpv1.LocalSecretReference{Name: "hook-init"},
					Key:                  "settings",
				},
			},
		},
	}
	meta.SetExternalName(hook, "team.init-only")
	t.Cleanup(func() { _ = store.Remove(hook) })
	secrets := workspaceSecretFixture{
		ref:  xpv1.SecretReference{Namespace: "team", Name: "hook-init"},
		data: map[string][]byte{"settings": []byte(`{"threshold":1}`)},
	}
	dir := prepareWorkspaceFixture(t, store, hook, secrets)
	state, err := readState(filepath.Join(dir, stateFilename))
	if err != nil {
		t.Fatal(err)
	}
	var attrs map[string]any
	if err := json.Unmarshal(state.GetAttributes(), &attrs); err != nil {
		t.Fatal(err)
	}
	if got, _ := attrs[settingsAttribute].(string); got != `{"threshold":1}` {
		t.Fatalf("init-only settings seeded as %q; want original init value without rotation sentinel", got)
	}
}

func TestStrictSecretClientRejectsMissingSecretOrKey(t *testing.T) {
	store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
	hook := &namespaced.Hook{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "missing-sec", UID: uuid.NewUUID()},
		Spec: namespaced.HookSpec{
			ForProvider: namespaced.HookParameters{
				SettingsSecretRef: &xpv1.LocalSecretKeySelector{
					LocalSecretReference: xpv1.LocalSecretReference{Name: "absent-secret"},
					Key:                  "settings",
				},
			},
		},
	}
	t.Cleanup(func() { _ = store.Remove(hook) })
	cfg := config.GetProvider().Resources[hookKind]
	if _, err := store.prepare(t.Context(), nopSecretClient{}, hook, fixtureSetup(), cfg); err == nil || !strings.Contains(err.Error(), "missing key") {
		t.Fatalf("prepare with missing key = %v; want explicit missing-key error", err)
	}
}

func TestWorkspaceRedactsRawSensitiveInputs(t *testing.T) {
	ref := xpv1.SecretReference{Name: "sensitive-input", Namespace: "redaction-team"}
	const inputKey = "value"
	const raw = `{"a":"$${x}","b":"${y}","c":"%{z}"}`
	configObj := &cluster.Config{}
	configObj.Spec.ForProvider.DocumentSecretRef = &xpv1.SecretKeySelector{SecretReference: ref, Key: inputKey}
	hookObj := &namespaced.Hook{ObjectMeta: metav1.ObjectMeta{Namespace: ref.Namespace}}
	hookObj.Spec.ForProvider.SettingsSecretRef = &xpv1.LocalSecretKeySelector{
		LocalSecretReference: xpv1.LocalSecretReference{Name: ref.Name}, Key: inputKey,
	}
	for _, obj := range []resource.Terraformed{configObj, hookObj} {
		t.Run(obj.GetTerraformResourceType(), func(t *testing.T) {
			obj.SetName("redaction")
			obj.SetUID(uuid.NewUUID())
			store := NewWorkspaceStore(logging.NewNopLogger(), &feature.Flags{})
			t.Cleanup(func() { _ = store.Remove(obj) })
			secrets := workspaceSecretFixture{ref: ref, data: map[string][]byte{inputKey: []byte(raw)}}
			cfg := config.GetProvider().Resources[obj.GetTerraformResourceType()]
			_, extra, err := store.prepareWithSecrets(t.Context(), secrets, obj, fixtureSetup(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			filter := terraformOutputFilter(fixtureSetup(), extra...)
			for _, leaked := range []string{raw, clients.EscapeTerraformTemplate(raw)} {
				if got := filter("Error: " + leaked); strings.Contains(got, leaked) {
					t.Fatalf("filter left the sensitive input in %q", got)
				}
			}
		})
	}
}

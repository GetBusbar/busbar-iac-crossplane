package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/feature"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/config"
	upjet "github.com/crossplane/upjet/v2/pkg/controller"
	"github.com/crossplane/upjet/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kexec "k8s.io/utils/exec"
	"sigs.k8s.io/controller-runtime/pkg/client"

	clusterv1alpha1 "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/busbar/v1alpha1"
	namespacedv1alpha1 "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/busbar/v1alpha1"
	"github.com/GetBusbar/busbar-iac-crossplane/internal/clients"
)

const (
	terraformImport = "import"
	terraformApply  = "apply"
	terraformNoLock = "-lock=false"
)

func NewConnector(kube client.Client, store *WorkspaceStore, setup terraform.SetupFn, cfg *config.Resource, opts ...upjet.Option) managed.ExternalConnector {
	return managed.ExternalConnectorFn(func(ctx context.Context, mg xpresource.Managed) (managed.ExternalClient, error) {
		if kube == nil {
			return nil, errors.New("connector requires a Kubernetes client")
		}
		if tr, ok := mg.(resource.Terraformed); ok && meta.WasDeleted(mg) && tr.GetTerraformResourceType() == configKind {
			return &managed.NopClient{}, nil
		}
		ts, err := setup(ctx, kube, mg)
		if err != nil {
			return nil, err
		}
		upstream := upjet.NewConnector(kube, store, func(context.Context, client.Client, xpresource.Managed) (terraform.Setup, error) {
			return ts, nil
		}, cfg, opts...)
		external, err := upstream.Connect(ctx, mg)
		if err != nil {
			return nil, err
		}
		return &externalClient{
			ExternalClient:            external,
			configuration:             cfg,
			executor:                  clients.TerraformExecutor(ts.ClientMetadata[clients.NamespaceOwned]),
			kube:                      kube,
			filter:                    terraformOutputFilter(ts),
			managementPoliciesEnabled: store.flags.Enabled(feature.EnableBetaManagementPolicies),
		}, nil
	})
}

type externalClient struct {
	managed.ExternalClient
	configuration             *config.Resource
	executor                  kexec.Interface
	kube                      client.Client
	filter                    func(string) string
	managementPoliciesEnabled bool
}

// Use legacy policies for resources that were paused before the feature was disabled.
func useEffectiveManagementPolicies(mg xpresource.Managed, enabled bool) func() {
	original := mg.GetManagementPolicies()
	if enabled || len(original) != 0 {
		return func() {}
	}
	mg.SetManagementPolicies(xpv1.ManagementPolicies{xpv1.ManagementActionAll})
	return func() { mg.SetManagementPolicies(original) }
}

func isReadOrDeleteOnly(mg xpresource.Managed) bool {
	policies := mg.GetManagementPolicies()
	return len(policies) > 0 && !slices.Contains(policies, xpv1.ManagementActionAll) &&
		!slices.Contains(policies, xpv1.ManagementActionCreate) && !slices.Contains(policies, xpv1.ManagementActionUpdate)
}

func (e *externalClient) Observe(ctx context.Context, mg xpresource.Managed) (managed.ExternalObservation, error) {
	defer useEffectiveManagementPolicies(mg, e.managementPoliciesEnabled)()
	tr, ok := mg.(resource.Terraformed)
	if !ok {
		return managed.ExternalObservation{}, errors.New("expected terraformed resource")
	}
	if meta.WasDeleted(mg) {
		return e.observeDeletion(ctx, tr)
	}
	if !isReadOrDeleteOnly(mg) {
		return e.ExternalClient.Observe(ctx, mg)
	}
	return e.observeImport(ctx, tr)
}

func (e *externalClient) observeDeletion(ctx context.Context, tr resource.Terraformed) (managed.ExternalObservation, error) {
	state, err := readState(filepath.Join(workspaceDir(tr), stateFilename))
	if err != nil {
		return managed.ExternalObservation{}, err
	}
	if stateMatchesIdentity(state, tr) {
		return managed.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
	}
	// Import reloads the external object by its recorded ID. Repeating this
	// after destroy verifies that it is actually absent before finalization.
	return e.observeImport(ctx, tr)
}

func (e *externalClient) observeImport(ctx context.Context, tr resource.Terraformed) (managed.ExternalObservation, error) {
	id := meta.GetExternalName(tr)
	if id == "" {
		return managed.ExternalObservation{}, nil
	}
	dir := workspaceDir(tr)
	path := filepath.Join(dir, stateFilename)
	// An observe-only resource may already have state from a previous import.
	// Refresh it through the same CLI instead of importing over an instance.
	state, err := readState(path)
	if err != nil {
		return managed.ExternalObservation{}, err
	}
	var args []string
	if !stateMatchesIdentity(state, tr) {
		if len(state.Resources) != 0 {
			state.Resources = nil
			state.RootOutputs = nil
			if err := writeJSON(path, state); err != nil {
				return managed.ExternalObservation{}, err
			}
		}
		args = []string{terraformImport, terraformNoInput, terraformNoLock, tr.GetTerraformResourceType() + "." + terraformLabel(tr.GetName()), id}
	} else {
		args = []string{terraformApply, "-refresh-only", "-auto-approve", terraformNoInput, terraformNoLock, "-json"}
	}
	absent, err := e.runObservation(ctx, dir, args)
	if err != nil || absent {
		return managed.ExternalObservation{}, err
	}
	return e.observeState(tr, path, args[0] == terraformImport)
}

func (e *externalClient) observeState(tr resource.Terraformed, path string, imported bool) (managed.ExternalObservation, error) {
	state, err := readState(path)
	if err != nil {
		return managed.ExternalObservation{}, err
	}
	if state.GetAttributes() == nil {
		if imported {
			return managed.ExternalObservation{}, errors.New("terraform import succeeded without writing a resource instance")
		}
		return managed.ExternalObservation{}, nil
	}
	if !stateMatchesIdentity(state, tr) {
		return managed.ExternalObservation{}, errors.New("terraform observation returned a different resource identity")
	}
	if meta.WasDeleted(tr) {
		return managed.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
	}
	return e.importedObservation(tr, state.GetAttributes())
}

func (e *externalClient) runObservation(ctx context.Context, dir string, args []string) (bool, error) { //nolint:gocyclo // keep operation and subprocess result handling together
	output, err := runTerraform(ctx, e.executor, dir, args...)
	if err == nil {
		return false, nil
	}
	operation := "refresh"
	if args[0] == terraformImport {
		operation = terraformImport
	}
	if cause := ctx.Err(); cause != nil {
		return false, fmt.Errorf("terraform %s failed: %w", operation, cause)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return false, fmt.Errorf("terraform %s failed: %w", operation, context.DeadlineExceeded)
	}
	if errors.Is(err, context.Canceled) {
		return false, fmt.Errorf("terraform %s failed: %w", operation, context.Canceled)
	}
	diagnostic := string(output)
	if e.filter != nil {
		diagnostic = e.filter(diagnostic)
	}
	if operation == terraformImport && strings.Contains(diagnostic, "Cannot import non-existent remote object") {
		return true, nil
	}
	// Terraform can print resource data and gateway response bodies. Classify
	// known diagnostics without returning arbitrary subprocess text.
	category := observationFailureCategory(diagnostic)
	var exitErr kexec.ExitError
	if errors.As(err, &exitErr) && exitErr.Exited() {
		return false, fmt.Errorf("terraform %s failed (exit status %d): %s", operation, exitErr.ExitStatus(), category)
	}
	return false, fmt.Errorf("terraform %s failed: %s", operation, category)
}

func observationFailureCategory(diagnostic string) string {
	diagnostic = strings.ToLower(diagnostic)
	switch {
	case strings.Contains(diagnostic, "timeout"), strings.Contains(diagnostic, "deadline exceeded"):
		return "timeout"
	case strings.Contains(diagnostic, "unauthorized"), strings.Contains(diagnostic, "forbidden"):
		return "authorization error"
	case strings.Contains(diagnostic, "connection refused"):
		return "connection refused"
	case strings.Contains(diagnostic, "gateway"), strings.Contains(diagnostic, "busbar rejected"):
		return "gateway error"
	default:
		return "subprocess error"
	}
}

func (e *externalClient) importedObservation(tr resource.Terraformed, state []byte) (managed.ExternalObservation, error) {
	attrs := map[string]any{}
	if err := json.Unmarshal(state, &attrs); err != nil {
		return managed.ExternalObservation{}, err
	}
	if err := tr.SetObservation(attrs); err != nil {
		return managed.ExternalObservation{}, err
	}
	details, err := resource.GetConnectionDetails(attrs, tr, e.configuration)
	if err != nil {
		return managed.ExternalObservation{}, err
	}
	tr.SetConditions(xpv1.Available())
	return managed.ExternalObservation{ResourceExists: true, ResourceUpToDate: true, ConnectionDetails: details}, nil
}

func (e *externalClient) Create(ctx context.Context, mg xpresource.Managed) (managed.ExternalCreation, error) {
	defer useEffectiveManagementPolicies(mg, e.managementPoliciesEnabled)()
	if meta.WasDeleted(mg) {
		return managed.ExternalCreation{}, errors.New("cannot create a deleting resource")
	}
	if isReadOrDeleteOnly(mg) {
		return managed.ExternalCreation{}, errors.New("cannot create a read/delete-only resource")
	}
	reserved, err := e.reserveConnectionSecret(ctx, mg)
	if err != nil {
		return managed.ExternalCreation{}, err
	}
	creation, err := e.ExternalClient.Create(ctx, mg)
	if err != nil || reserved == nil {
		return creation, err
	}
	if err := e.persistConnectionSecret(ctx, reserved, creation.ConnectionDetails); err != nil {
		return managed.ExternalCreation{}, e.revokeUnpublishedKey(ctx, mg, err)
	}
	return creation, nil
}

func (e *externalClient) persistConnectionSecret(ctx context.Context, reserved *corev1.Secret, details managed.ConnectionDetails) error {
	if len(details) == 0 {
		return errors.New("VirtualKey creation returned no connection details")
	}
	desired := reserved.DeepCopy()
	desired.Type = xpresource.SecretTypeConnection
	desired.Data = details
	delete(desired.Annotations, connectionWriteCheck)
	patch := client.MergeFromWithOptions(reserved, client.MergeFromWithOptimisticLock{})
	return e.kube.Patch(ctx, desired, patch)
}

func (e *externalClient) revokeUnpublishedKey(ctx context.Context, mg xpresource.Managed, persistErr error) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := e.destroyUnpublishedKey(cleanupCtx, mg); err != nil {
		return fmt.Errorf("persist VirtualKey connection Secret: %w; revocation failed (manual cleanup may be required): %w", persistErr, err)
	}
	return fmt.Errorf("persist VirtualKey connection Secret: %w; newly minted key revoked", persistErr)
}

func (e *externalClient) destroyUnpublishedKey(ctx context.Context, mg xpresource.Managed) (err error) {
	tr, ok := mg.(resource.Terraformed)
	if !ok {
		return errors.New("expected terraformed resource")
	}
	restore, err := allowUnpublishedKeyDestroy(tr)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, restore()) }()
	_, err = e.ExternalClient.Delete(ctx, mg)
	return err
}

func (e *externalClient) Update(ctx context.Context, mg xpresource.Managed) (managed.ExternalUpdate, error) {
	defer useEffectiveManagementPolicies(mg, e.managementPoliciesEnabled)()
	if meta.WasDeleted(mg) {
		return managed.ExternalUpdate{}, errors.New("cannot update a deleting resource")
	}
	if isReadOrDeleteOnly(mg) {
		return managed.ExternalUpdate{}, errors.New("cannot update a read/delete-only resource")
	}
	if err := requireConnectionSecret(mg); err != nil {
		return managed.ExternalUpdate{}, err
	}
	return e.ExternalClient.Update(ctx, mg)
}

func (e *externalClient) Delete(ctx context.Context, mg xpresource.Managed) (managed.ExternalDelete, error) {
	defer useEffectiveManagementPolicies(mg, e.managementPoliciesEnabled)()
	policies := mg.GetManagementPolicies()
	if isReadOrDeleteOnly(mg) && !slices.Contains(policies, xpv1.ManagementActionDelete) {
		return managed.ExternalDelete{}, errors.New("management policies do not permit deletion")
	}
	if meta.GetExternalName(mg) == "" {
		return managed.ExternalDelete{}, nil
	}
	tr, ok := mg.(resource.Terraformed)
	if !ok {
		return managed.ExternalDelete{}, errors.New("expected terraformed resource")
	}
	state, err := readState(filepath.Join(workspaceDir(mg), stateFilename))
	if err != nil {
		return managed.ExternalDelete{}, err
	}
	if !stateMatchesIdentity(state, tr) {
		return managed.ExternalDelete{}, errors.New("terraform state does not match the external name for deletion")
	}
	return e.ExternalClient.Delete(ctx, mg)
}

const connectionWriteCheck = "busbar.crossplane.io/connection-write-check"

func (e *externalClient) reserveConnectionSecret(ctx context.Context, mg xpresource.Managed) (*corev1.Secret, error) { //nolint:gocyclo // keep reservation and ownership checks in order
	if err := requireConnectionSecret(mg); err != nil {
		return nil, err
	}
	var desired *corev1.Secret
	switch key := mg.(type) {
	case *clusterv1alpha1.VirtualKey:
		desired = xpresource.ConnectionSecretFor(key, clusterv1alpha1.VirtualKey_GroupVersionKind)
	case *namespacedv1alpha1.VirtualKey:
		desired = xpresource.LocalConnectionSecretFor(key, namespacedv1alpha1.VirtualKey_GroupVersionKind)
	default:
		return nil, nil
	}
	if e.kube == nil || mg.GetUID() == "" {
		return nil, errors.New("connection secret reservation requires a Kubernetes client and resource UID")
	}
	current := &corev1.Secret{}
	err := e.kube.Get(ctx, client.ObjectKeyFromObject(desired), current)
	if apierrors.IsNotFound(err) {
		if err := e.kube.Create(ctx, desired); err != nil {
			return nil, fmt.Errorf("reserve connection secret destination: %w", err)
		}
		current = desired
	} else if err != nil {
		return nil, fmt.Errorf("read connection secret destination: %w", err)
	}
	if !metav1.IsControlledBy(current, mg) {
		return nil, errors.New("connection secret destination already exists and is not controlled by this VirtualKey")
	}
	if current.Immutable != nil && *current.Immutable {
		return nil, errors.New("connection secret destination is immutable")
	}
	// Crossplane publishes with a merge patch. Verify that the caller can
	// patch the reserved version without changing its data or metadata.
	probe := current.DeepCopy()
	probe.Type = desired.Type
	if probe.Annotations == nil {
		probe.Annotations = make(map[string]string)
	}
	probe.Annotations[connectionWriteCheck] = string(mg.GetUID())
	patch := client.MergeFromWithOptions(current, client.MergeFromWithOptimisticLock{})
	if err := e.kube.Patch(ctx, probe, patch, client.DryRunAll); err != nil {
		return nil, fmt.Errorf("check connection secret destination write access: %w", err)
	}
	return current, nil
}

func requireConnectionSecret(mg xpresource.Managed) error {
	switch key := mg.(type) {
	case *clusterv1alpha1.VirtualKey:
		ref := key.GetWriteConnectionSecretToReference()
		if ref == nil || ref.Name == "" || ref.Namespace == "" {
			return errors.New("VirtualKey creation requires a connection Secret name and namespace")
		}
	case *namespacedv1alpha1.VirtualKey:
		ref := key.GetWriteConnectionSecretToReference()
		if ref == nil || ref.Name == "" {
			return errors.New("VirtualKey creation requires a connection Secret name")
		}
	}
	return nil
}

func clearSensitiveInit(tr resource.Terraformed) {
	switch object := tr.(type) {
	case *clusterv1alpha1.Hook:
		object.Spec.InitProvider.SettingsSecretRef = nil
	case *namespacedv1alpha1.Hook:
		object.Spec.InitProvider.SettingsSecretRef = nil
	case *clusterv1alpha1.Config:
		object.Spec.InitProvider.DocumentSecretRef = nil
	case *namespacedv1alpha1.Config:
		object.Spec.InitProvider.DocumentSecretRef = nil
	}
}

func clearDeletionSecrets(tr resource.Terraformed) {
	clearSensitiveInit(tr)
	switch object := tr.(type) {
	case *clusterv1alpha1.Hook:
		object.Spec.ForProvider.SettingsSecretRef = nil
	case *namespacedv1alpha1.Hook:
		object.Spec.ForProvider.SettingsSecretRef = nil
	case *clusterv1alpha1.VirtualKey:
		object.SetWriteConnectionSecretToReference(nil)
	case *namespacedv1alpha1.VirtualKey:
		object.SetWriteConnectionSecretToReference(nil)
	}
}

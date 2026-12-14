package controller

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/config"
	upjet "github.com/crossplane/upjet/v2/pkg/controller"
	"github.com/crossplane/upjet/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	kexec "k8s.io/utils/exec"
	"sigs.k8s.io/controller-runtime/pkg/client"

	clusterv1alpha1 "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/busbar/v1alpha1"
	namespacedv1alpha1 "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/busbar/v1alpha1"
	"github.com/GetBusbar/busbar-iac-crossplane/internal/clients"
)

func NewConnector(kube client.Client, store *WorkspaceStore, setup terraform.SetupFn, cfg *config.Resource, opts ...upjet.Option) managed.ExternalConnector {
	return managed.ExternalConnectorFn(func(ctx context.Context, mg xpresource.Managed) (managed.ExternalClient, error) {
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
			ExternalClient: external,
			configuration:  cfg,
			executor:       clients.TerraformExecutor(ts.ClientMetadata[clients.NamespaceOwned]),
		}, nil
	})
}

type externalClient struct {
	managed.ExternalClient
	configuration *config.Resource
	executor      kexec.Interface
}

func (e *externalClient) Observe(ctx context.Context, mg xpresource.Managed) (managed.ExternalObservation, error) {
	tr, ok := mg.(resource.Terraformed)
	if !ok {
		return managed.ExternalObservation{}, errors.New("expected terraformed resource")
	}
	if meta.WasDeleted(mg) {
		return e.observeDeletion(ctx, tr)
	}
	policies := mg.GetManagementPolicies()
	if slices.Contains(policies, xpv1.ManagementActionAll) || slices.Contains(policies, xpv1.ManagementActionCreate) || slices.Contains(policies, xpv1.ManagementActionUpdate) {
		return e.ExternalClient.Observe(ctx, mg)
	}
	return e.observeImport(ctx, tr)
}

func (e *externalClient) observeDeletion(ctx context.Context, tr resource.Terraformed) (managed.ExternalObservation, error) {
	state, err := readState(filepath.Join(workspaceDir(tr), stateFilename))
	if err != nil {
		return managed.ExternalObservation{}, err
	}
	if state.GetAttributes() != nil {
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
	if state.GetAttributes() == nil {
		args = []string{"import", "-input=false", "-lock=false", tr.GetTerraformResourceType() + "." + terraformLabel(tr.GetName()), id}
	} else {
		args = []string{"apply", "-refresh-only", "-auto-approve", "-input=false", "-lock=false", "-json"}
	}
	absent, err := e.runObservation(ctx, dir, args)
	if err != nil || absent {
		return managed.ExternalObservation{}, err
	}
	return e.observeState(tr, path, args[0] == "import")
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
	if meta.WasDeleted(tr) {
		return managed.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
	}
	return e.importedObservation(tr, state.GetAttributes())
}

func (e *externalClient) runObservation(ctx context.Context, dir string, args []string) (bool, error) {
	output, err := runTerraform(ctx, e.executor, dir, args...)
	if err == nil {
		return false, nil
	}
	if args[0] == "import" && strings.Contains(string(output), "Cannot import non-existent remote object") {
		return true, nil
	}
	return false, errors.New("terraform could not observe the recorded external resource")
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
	if meta.WasDeleted(mg) {
		return managed.ExternalCreation{}, errors.New("cannot create a deleting resource")
	}
	if err := requireConnectionSecret(mg); err != nil {
		return managed.ExternalCreation{}, err
	}
	return e.ExternalClient.Create(ctx, mg)
}

func (e *externalClient) Update(ctx context.Context, mg xpresource.Managed) (managed.ExternalUpdate, error) {
	if meta.WasDeleted(mg) {
		return managed.ExternalUpdate{}, errors.New("cannot update a deleting resource")
	}
	if err := requireConnectionSecret(mg); err != nil {
		return managed.ExternalUpdate{}, err
	}
	return e.ExternalClient.Update(ctx, mg)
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

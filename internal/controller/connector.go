package controller

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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
	tfjson "github.com/crossplane/upjet/v2/pkg/resource/json"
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
	appliedSensitiveDigestAnnotation = "busbar.crossplane.io/applied-sensitive-sha256"
	hookAdoptAnnotation              = "busbar.crossplane.io/adopt-existing-hook"
	// createOutcomeUnknownAnnotation blocks VirtualKey create retries after an
	// apply was cut off by its deadline and may have minted an untracked key.
	createOutcomeUnknownAnnotation = "busbar.crossplane.io/create-outcome-unknown"
	// maxHookNameLength is the busbar_hook name limit in the pinned provider schema.
	maxHookNameLength          = 256
	credentialToken            = "token"
	terraformImport            = "import"
	terraformApply             = "apply"
	terraformNoLock            = "-lock=false"
	virtualKeyCreateTimeout    = 25 * time.Second
	publishTimeout             = 10 * time.Second
	externalNamePersistTimeout = 10 * time.Second
	revokeTimeout              = 25 * time.Second
	secretClearTimeout         = 10 * time.Second

	// UnpublishedKeyRollbackBudget covers publication, detached external-name
	// persistence, revocation, and clearing the revoked token in sequence.
	UnpublishedKeyRollbackBudget = publishTimeout + externalNamePersistTimeout + revokeTimeout + secretClearTimeout

	// VirtualKeyCreateBudget covers detached VirtualKey apply plus the
	// unpublished-key rollback.
	VirtualKeyCreateBudget = virtualKeyCreateTimeout + UnpublishedKeyRollbackBudget
)

// NamespacedHookExternalName initializes a namespaced Hook's crossplane.io/external-name
// to "<namespace>.<name>" when unset so two namespaces sharing a ClusterProviderConfig
// cannot silently collide on or adopt each other's gateway hook.
type NamespacedHookExternalName struct {
	kube client.Client
}

// NewNamespacedHookExternalName returns an initializer that prefixes namespaced Hook
// external names with "<namespace>.".
func NewNamespacedHookExternalName(kube client.Client) *NamespacedHookExternalName {
	return &NamespacedHookExternalName{kube: kube}
}

// Initialize sets crossplane.io/external-name to "<namespace>.<name>" if empty.
func (e *NamespacedHookExternalName) Initialize(ctx context.Context, mg xpresource.Managed) error {
	if meta.GetExternalName(mg) != "" {
		return nil
	}
	name := mg.GetName()
	if ns := mg.GetNamespace(); ns != "" {
		name = ns + "." + name
	}
	if len(name) > maxHookNameLength {
		return fmt.Errorf("generated Hook name \"<namespace>.<name>\" is %d characters, but Busbar allows at most %d; shorten metadata.name, or set crossplane.io/external-name and %s=true", len(name), maxHookNameLength, hookAdoptAnnotation)
	}
	meta.SetExternalName(mg, name)
	return e.kube.Update(ctx, mg)
}

func NewConnector(kube client.Client, store *WorkspaceStore, setup terraform.SetupFn, cfg *config.Resource, opts ...upjet.Option) managed.ExternalConnector {
	return managed.ExternalConnectorFn(func(ctx context.Context, mg xpresource.Managed) (managed.ExternalClient, error) {
		if kube == nil {
			return nil, errors.New("connector requires a Kubernetes client")
		}
		if tr, ok := mg.(resource.Terraformed); ok && meta.WasDeleted(mg) && tr.GetTerraformResourceType() == configKind {
			return &managed.NopClient{}, nil
		}
		if neverCreated(mg) {
			return &managed.NopClient{}, nil
		}
		ts, err := setup(ctx, kube, mg)
		if err != nil {
			return nil, err
		}
		providerVariants := collectProviderRedactionVariants(ts)
		scopedStore := store.withProviderVariants(ts, providerVariants)
		upstream := upjet.NewConnector(kube, scopedStore, func(context.Context, client.Client, xpresource.Managed) (terraform.Setup, error) {
			return ts, nil
		}, cfg, opts...)
		external, err := upstream.Connect(ctx, mg)
		if err != nil {
			if rmErr := cleanupOrphanWorkspace(store, mg); rmErr != nil {
				return nil, errors.Join(err, rmErr)
			}
			return nil, err
		}
		return &externalClient{
			ExternalClient:            external,
			configuration:             cfg,
			executor:                  clients.TerraformExecutor(ts.ClientMetadata[clients.NamespaceOwned]),
			kube:                      kube,
			store:                     scopedStore,
			filter:                    newOutputFilter(providerVariants),
			digestKey:                 sensitiveDigestKey(ts),
			managementPoliciesEnabled: store.flags.Enabled(feature.EnableBetaManagementPolicies),
		}, nil
	})
}

func hasCreateMarker(mg xpresource.Managed) bool {
	ann := mg.GetAnnotations()
	return ann[meta.AnnotationKeyExternalCreatePending] != "" ||
		ann[meta.AnnotationKeyExternalCreateSucceeded] != "" ||
		ann[createOutcomeUnknownAnnotation] != ""
}

// A deleted resource with no create attempt never reached the gateway, so its
// finalizer must not depend on provider config access. For Hooks, whose external
// name is populated by the initializer before Connect, absence of create markers
// and observed gateway state proves no gateway hook needs deletion unless adoption
// or read/delete-only mode applies.
func neverCreated(mg xpresource.Managed) bool {
	if !meta.WasDeleted(mg) {
		return false
	}
	if hasCreateMarker(mg) {
		return false
	}
	ann := mg.GetAnnotations()
	if tr, ok := mg.(resource.Terraformed); ok && tr.GetTerraformResourceType() == hookKind {
		return !isReadOrDeleteOnly(mg) && ann[hookAdoptAnnotation] != "true" && !hookObserved(mg)
	}
	return meta.GetExternalName(mg) == ""
}

func hookObserved(mg xpresource.Managed) bool {
	if mg.GetCondition(xpv1.TypeReady).Status == corev1.ConditionTrue {
		return true
	}
	tr, ok := mg.(resource.Terraformed)
	if !ok {
		return false
	}
	obs, err := tr.GetObservation()
	return err == nil && len(obs) > 0
}

type externalClient struct {
	managed.ExternalClient
	configuration             *config.Resource
	executor                  kexec.Interface
	kube                      client.Client
	store                     *WorkspaceStore
	filter                    func(string) string
	digestKey                 []byte
	managementPoliciesEnabled bool
}

// cleanupOrphanWorkspace removes a UID workspace when Connect or Observe fails
// (or an observe-only resource is absent) on a resource that does not yet carry
// a finalizer and has no create marker, preventing plaintext credentials from
// leaking on disk if the resource is deleted before its first successful Observe.
// A workspace for an external name alone is rebuilt from that name on the next
// Connect.
func cleanupOrphanWorkspace(store *WorkspaceStore, mg xpresource.Managed) error {
	if store == nil || mg == nil || mg.GetUID() == "" {
		return nil
	}
	if slices.Contains(mg.GetFinalizers(), managed.FinalizerName) || hasCreateMarker(mg) {
		return nil
	}
	return store.Remove(mg)
}

// Use legacy deletion semantics when the management policies feature is disabled.
func useEffectiveManagementPolicies(mg xpresource.Managed, enabled bool) func() {
	if enabled {
		return func() {}
	}
	original := mg.GetManagementPolicies()
	effective := xpv1.ManagementPolicies{xpv1.ManagementActionAll}
	if isLegacyOrphan(mg) {
		effective = xpv1.ManagementPolicies{
			xpv1.ManagementActionObserve, xpv1.ManagementActionCreate,
			xpv1.ManagementActionUpdate, xpv1.ManagementActionLateInitialize,
		}
	}
	mg.SetManagementPolicies(effective)
	return func() { mg.SetManagementPolicies(original) }
}

func isLegacyOrphan(mg xpresource.Managed) bool {
	legacy, ok := mg.(interface{ GetDeletionPolicy() xpv1.DeletionPolicy })
	return ok && legacy.GetDeletionPolicy() == xpv1.DeletionOrphan
}

func isReadOrDeleteOnly(mg xpresource.Managed) bool {
	policies := mg.GetManagementPolicies()
	return len(policies) > 0 && !slices.Contains(policies, xpv1.ManagementActionAll) &&
		!slices.Contains(policies, xpv1.ManagementActionCreate) && !slices.Contains(policies, xpv1.ManagementActionUpdate)
}

func (e *externalClient) Observe(ctx context.Context, mg xpresource.Managed) (managed.ExternalObservation, error) {
	defer useEffectiveManagementPolicies(mg, e.managementPoliciesEnabled)()
	defer clearWorkspaceExit(mg)
	tr, ok := mg.(resource.Terraformed)
	if !ok {
		return managed.ExternalObservation{}, errors.New("expected terraformed resource")
	}
	if meta.WasDeleted(mg) {
		obs, err := e.observeDeletion(ctx, tr)
		if err != nil {
			if rmErr := cleanupOrphanWorkspace(e.store, mg); rmErr != nil {
				return obs, errors.Join(err, rmErr)
			}
		}
		return obs, err
	}
	if !isReadOrDeleteOnly(mg) {
		return e.observeManaged(ctx, mg)
	}
	obs, err := e.observeImport(ctx, tr)
	if err != nil || !obs.ResourceExists {
		if rmErr := cleanupOrphanWorkspace(e.store, mg); rmErr != nil {
			return obs, errors.Join(err, rmErr)
		}
	}
	return obs, err
}

func (e *externalClient) clearResolvedCreateUnknown(ctx context.Context, mg xpresource.Managed, obs managed.ExternalObservation) error {
	if !obs.ResourceExists || meta.GetExternalName(mg) == "" || mg.GetAnnotations()[createOutcomeUnknownAnnotation] == "" {
		return nil
	}
	if err := e.deleteAnnotationsWithRetry(ctx, mg, createOutcomeUnknownAnnotation); err != nil {
		return fmt.Errorf("clear %s annotation: %w", createOutcomeUnknownAnnotation, err)
	}
	return nil
}

func (e *externalClient) observeManaged(ctx context.Context, mg xpresource.Managed) (managed.ExternalObservation, error) {
	// Upjet plans only for resources already marked Available, and reports
	// up to date without a plan while it marks them or updates their spec.
	planned := mg.GetCondition(xpv1.TypeReady).Equal(xpv1.Available())
	obs, err := e.ExternalClient.Observe(ctx, mg)
	if err != nil {
		if rmErr := cleanupOrphanWorkspace(e.store, mg); rmErr != nil {
			return obs, errors.Join(err, rmErr)
		}
		return obs, err
	}
	if err := e.clearResolvedCreateUnknown(ctx, mg, obs); err != nil {
		return obs, err
	}
	if planned && obs.ResourceExists && obs.ResourceUpToDate && !obs.ResourceLateInitialized {
		if err := e.recordAppliedSensitiveDigest(ctx, mg, false); err != nil {
			return obs, err
		}
	}
	return obs, nil
}

func (e *externalClient) observeDeletion(ctx context.Context, tr resource.Terraformed) (managed.ExternalObservation, error) {
	state, err := readState(filepath.Join(workspaceDir(tr), stateFilename))
	if err != nil {
		return managed.ExternalObservation{}, err
	}
	if stateMatchesIdentity(state, tr) || (meta.GetExternalName(tr) == "" && hasCreateMarker(tr) && stateIdentity(state, tr.GetTerraformResourceType()) != "") {
		return managed.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
	}
	if meta.GetExternalName(tr) == "" && tr.GetAnnotations()[createOutcomeUnknownAnnotation] != "" {
		return managed.ExternalObservation{}, errCreateOutcomeUnknown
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
	lateInit := false
	if slices.Contains(tr.GetManagementPolicies(), xpv1.ManagementActionLateInitialize) {
		var err error
		lateInit, err = tr.LateInitialize(state)
		if err != nil {
			return managed.ExternalObservation{}, err
		}
	}
	if err := tr.SetObservation(attrs); err != nil {
		return managed.ExternalObservation{}, err
	}
	details, err := resource.GetConnectionDetails(attrs, tr, e.configuration)
	if err != nil {
		return managed.ExternalObservation{}, err
	}
	tr.SetConditions(xpv1.Available())
	return managed.ExternalObservation{
		ResourceExists:          true,
		ResourceUpToDate:        true,
		ResourceLateInitialized: lateInit,
		ConnectionDetails:       details,
	}, nil
}

func (e *externalClient) Create(ctx context.Context, mg xpresource.Managed) (managed.ExternalCreation, error) {
	defer useEffectiveManagementPolicies(mg, e.managementPoliciesEnabled)()
	if meta.WasDeleted(mg) {
		return managed.ExternalCreation{}, errors.New("cannot create a deleting resource")
	}
	if isReadOrDeleteOnly(mg) {
		return managed.ExternalCreation{}, errors.New("cannot create a read/delete-only resource")
	}
	if mg.GetAnnotations()[createOutcomeUnknownAnnotation] != "" {
		return managed.ExternalCreation{}, errCreateOutcomeUnknown
	}
	reserved, err := e.reserveConnectionSecret(ctx, mg)
	if err != nil {
		return managed.ExternalCreation{}, err
	}
	if reserved != nil {
		return e.createVirtualKey(ctx, mg, reserved)
	}
	creation, err := e.ExternalClient.Create(ctx, mg)
	clearWorkspaceExit(mg)
	if err != nil {
		return creation, err
	}
	return creation, e.recordAppliedSensitiveDigest(ctx, mg, true)
}

func clearWorkspaceExit(mg xpresource.Managed) {
	if mg != nil && mg.GetUID() != "" {
		clients.ClearTerraformExit(workspaceDir(mg))
	}
}

func (e *externalClient) createVirtualKey(ctx context.Context, mg xpresource.Managed, reserved *corev1.Secret) (managed.ExternalCreation, error) {
	preCreate := mg.DeepCopyObject().(xpresource.Managed)
	clearWorkspaceExit(mg)
	defer clearWorkspaceExit(mg)
	createCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), virtualKeyCreateTimeout)
	defer cancel()
	creation, err := e.ExternalClient.Create(createCtx, mg)
	if err != nil {
		if virtualKeyApplyAmbiguous(createCtx, mg, err) {
			return creation, e.markCreateOutcomeUnknown(ctx, mg, err)
		}
		return creation, err
	}
	if err := e.publishMintedCredentials(ctx, mg, reserved, creation.ConnectionDetails); err != nil {
		// A failed or timed-out patch may still have committed the token.
		published := reserved
		if errors.Is(err, errReservationChanged) {
			published = nil
		}
		return managed.ExternalCreation{}, e.revokeUnpublishedKey(ctx, mg, "persist VirtualKey connection Secret", err, published, creation.ConnectionDetails)
	}
	if err := e.persistMintedExternalName(ctx, preCreate, mg); err != nil {
		return managed.ExternalCreation{}, e.revokeUnpublishedKey(ctx, mg, "persist VirtualKey external-name", err, reserved, creation.ConnectionDetails)
	}
	return creation, nil
}

// definite4xxPattern matches HTTP 4xx rejection status codes in Terraform/provider
// diagnostics while excluding 408 Request Timeout and 499 Client Closed Request,
// as well as arbitrary numbers in IPs, ports, or durations.
var definite4xxPattern = regexp.MustCompile(`(?i)(?:(?:http(?:/[0-9.]+)?|status(?:\s+code)?|returned|response|error|code)\s*[:=(\[]?\s*4(?:0[0-79]|1[0-7]|2[1-689]|31|51)\b|\b4(?:0[0-79]|1[0-7]|2[1-689]|31|51)\s+(?:bad request|unauthorized|forbidden|not found|method not allowed|not acceptable|conflict|gone|precondition failed|payload too large|content too large|request entity too large|unsupported media type|unprocessable|too many requests)\b|\bbusbar rejected\b[^0-9\n]{0,40}\b4(?:0[0-79]|1[0-7]|2[1-689]|31|51)\b)`)

func isDefinite4xxRejection(err error) bool {
	if err == nil {
		return false
	}
	return definite4xxPattern.MatchString(err.Error())
}

func readWorkspaceExitAndState(mg xpresource.Managed) (clients.TerraformExit, bool, bool) {
	tr, ok := mg.(resource.Terraformed)
	if !ok || mg.GetUID() == "" {
		return clients.TerraformExit{}, false, false
	}
	dir := workspaceDir(tr)
	exit, hasExit := clients.TakeTerraformExit(dir)
	state, err := readState(filepath.Join(dir, stateFilename))
	return exit, hasExit, err == nil && stateIdentity(state, tr.GetTerraformResourceType()) != ""
}

func virtualKeyApplyAmbiguous(createCtx context.Context, mg xpresource.Managed, applyErr error) bool {
	exit, hasExit, hasState := readWorkspaceExitAndState(mg)
	if createCtx.Err() != nil || errors.Is(applyErr, context.DeadlineExceeded) || hasState {
		return true
	}
	if !hasExit || !exit.Started {
		return false
	}
	return exitApplyAmbiguous(exit, applyErr)
}

func exitApplyAmbiguous(exit clients.TerraformExit, applyErr error) bool {
	if exit.ContextErr != nil || exit.Signaled || exit.ExitCode == 0 {
		return true
	}
	return !isDefinite4xxRejection(applyErr)
}

// persistMintedExternalName writes crossplane.io/external-name and
// external-create-succeeded under a detached context against the pre-create
// base object so a graceful SIGTERM during VirtualKey creation cannot orphan
// a minted, published key.
func (e *externalClient) persistMintedExternalName(ctx context.Context, preCreate, mg xpresource.Managed) error {
	externalName := meta.GetExternalName(mg)
	if externalName == "" {
		return nil
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), externalNamePersistTimeout)
	defer cancel()
	annotations := map[string]string{
		meta.AnnotationKeyExternalName:            externalName,
		meta.AnnotationKeyExternalCreateSucceeded: time.Now().UTC().Format(time.RFC3339),
	}
	return e.patchAnnotationsFromBaseWithRetry(persistCtx, preCreate, mg, annotations)
}

var errCreateOutcomeUnknown = errors.New("VirtualKey create timed out or ended ambiguously and may have minted a key on the gateway; " +
	"check GET /api/v1/admin/keys, revoke or adopt any such key, then remove the " + createOutcomeUnknownAnnotation + " annotation to allow retry or deletion")

// A detached apply that ran out of time may have committed on the gateway
// without Terraform recording state. Crossplane marks the create as failed,
// which would allow a retry to mint a second key, so block retries explicitly.
func (e *externalClient) markCreateOutcomeUnknown(ctx context.Context, mg xpresource.Managed, applyErr error) error {
	markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishTimeout)
	defer cancel()
	annotations := map[string]string{createOutcomeUnknownAnnotation: time.Now().UTC().Format(time.RFC3339)}
	if err := e.patchAnnotationsWithRetry(markCtx, mg, annotations); err != nil {
		// Crossplane still persists the in-memory annotations with its
		// external-create-failed marker.
		meta.AddAnnotations(mg, annotations)
		return fmt.Errorf("%w: %w; record %s annotation: %w", errCreateOutcomeUnknown, applyErr, createOutcomeUnknownAnnotation, err)
	}
	return fmt.Errorf("%w: %w", errCreateOutcomeUnknown, applyErr)
}

// errReservationChanged means publication wrote nothing because the reserved
// Secret was replaced, filled, or taken over by another owner.
var errReservationChanged = errors.New("connection Secret reservation changed before publication")

func (e *externalClient) publishMintedCredentials(ctx context.Context, mg xpresource.Managed, reserved *corev1.Secret, details managed.ConnectionDetails) error {
	publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishTimeout)
	defer cancel()
	target := reserved
	for attempt := range 3 {
		err := e.persistConnectionSecret(publishCtx, target, details)
		if !apierrors.IsConflict(err) {
			return err
		}
		fresh := &corev1.Secret{}
		if getErr := e.kube.Get(publishCtx, client.ObjectKeyFromObject(reserved), fresh); getErr != nil {
			return fmt.Errorf("read reserved connection Secret after conflict: %w", getErr)
		}
		if !metav1.IsControlledBy(fresh, mg) || len(fresh.Data) != 0 || fresh.UID != reserved.UID {
			return errReservationChanged
		}
		if attempt == 2 {
			return err
		}
		target = fresh
	}
	return nil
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

func (e *externalClient) revokeUnpublishedKey(ctx context.Context, mg xpresource.Managed, stage string, persistErr error, published *corev1.Secret, details managed.ConnectionDetails) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeTimeout)
	defer cancel()
	tr, ok := mg.(resource.Terraformed)
	if !ok {
		return revocationFailed(stage, persistErr, errors.New("expected terraformed resource"))
	}
	restore, err := allowUnpublishedKeyDestroy(tr)
	if err != nil {
		return revocationFailed(stage, persistErr, err)
	}
	_, err = e.ExternalClient.Delete(cleanupCtx, mg)
	clearWorkspaceExit(mg)
	// Report the destroy guard separately: failing to restore it does not
	// mean the key survived.
	restoreErr := restore()
	if err != nil {
		return revocationFailed(stage, persistErr, errors.Join(err, restoreErr))
	}
	var clearErr error
	if published != nil {
		clearErr = e.clearPublishedConnectionSecret(ctx, mg, published, details)
	}
	return formatRevokedError(stage, persistErr, clearErr, restoreErr)
}

func formatRevokedError(stage string, persistErr, clearErr, restoreErr error) error {
	switch {
	case clearErr != nil && restoreErr != nil:
		return fmt.Errorf("%s: %w; newly minted key revoked; clear VirtualKey connection Secret: %w; restore workspace destroy guard: %w", stage, persistErr, clearErr, restoreErr)
	case clearErr != nil:
		return fmt.Errorf("%s: %w; newly minted key revoked; clear VirtualKey connection Secret: %w", stage, persistErr, clearErr)
	case restoreErr != nil:
		return fmt.Errorf("%s: %w; newly minted key revoked; restore workspace destroy guard: %w", stage, persistErr, restoreErr)
	default:
		return fmt.Errorf("%s: %w; newly minted key revoked", stage, persistErr)
	}
}

func revocationFailed(stage string, persistErr, err error) error {
	return fmt.Errorf("%s: %w; revocation failed (manual cleanup may be required): %w", stage, persistErr, err)
}

func (e *externalClient) clearPublishedConnectionSecret(ctx context.Context, mg xpresource.Managed, published *corev1.Secret, details managed.ConnectionDetails) error {
	if e.kube == nil || len(details) == 0 {
		return nil
	}
	clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), secretClearTimeout)
	defer cancel()
	return e.patchEmptySecretOnce(clearCtx, mg, published, details, true)
}

func stripMintedConnectionKeys(desired *corev1.Secret, details managed.ConnectionDetails) bool {
	changed := false
	for key, minted := range details {
		if existing, ok := desired.Data[key]; ok && bytes.Equal(existing, minted) {
			delete(desired.Data, key)
			changed = true
		}
		if existing, ok := desired.StringData[key]; ok && existing == string(minted) {
			delete(desired.StringData, key)
			changed = true
		}
	}
	return changed
}

func (e *externalClient) patchEmptySecretOnce(ctx context.Context, mg xpresource.Managed, target *corev1.Secret, details managed.ConnectionDetails, retryOnConflict bool) error {
	current := &corev1.Secret{}
	if err := e.kube.Get(ctx, client.ObjectKeyFromObject(target), current); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(current, mg) || current.UID != target.UID {
		return errors.New("connection Secret ownership changed before clearing revoked token")
	}
	if len(current.Data) == 0 && len(current.StringData) == 0 {
		return nil
	}
	desired := current.DeepCopy()
	if !stripMintedConnectionKeys(desired, details) {
		return nil
	}
	patch := client.MergeFromWithOptions(current, client.MergeFromWithOptimisticLock{})
	err := e.kube.Patch(ctx, desired, patch)
	if retryOnConflict && apierrors.IsConflict(err) {
		return e.patchEmptySecretOnce(ctx, mg, target, details, false)
	}
	return err
}

func (e *externalClient) Update(ctx context.Context, mg xpresource.Managed) (managed.ExternalUpdate, error) {
	defer useEffectiveManagementPolicies(mg, e.managementPoliciesEnabled)()
	defer clearWorkspaceExit(mg)
	if meta.WasDeleted(mg) {
		return managed.ExternalUpdate{}, errors.New("cannot update a deleting resource")
	}
	if isReadOrDeleteOnly(mg) {
		return managed.ExternalUpdate{}, errors.New("cannot update a read/delete-only resource")
	}
	if err := requireConnectionSecret(mg); err != nil {
		return managed.ExternalUpdate{}, err
	}
	update, err := e.ExternalClient.Update(ctx, mg)
	if err != nil {
		return update, err
	}
	return update, e.recordAppliedSensitiveDigest(ctx, mg, false)
}

func sensitiveInputAttribute(kind string) string {
	switch kind {
	case configKind:
		return documentAttribute
	case hookKind:
		return settingsAttribute
	default:
		return ""
	}
}

// sensitiveDigestKey derives the key for applied-input digests from the admin
// credentials, so readers of the managed resource who cannot read its Secret
// cannot test guesses of the Secret content against the annotation. It
// returns nil when no secret credential material is available.
func sensitiveDigestKey(setup terraform.Setup) []byte {
	tenant := setup.ClientMetadata[clients.NamespaceOwned] != ""
	h := sha256.New()
	_, _ = h.Write([]byte(appliedSensitiveDigestAnnotation))
	found := false
	for _, source := range [...]struct{ key, env string }{
		{credentialToken, "BUSBAR_ADMIN_TOKEN"},
		{"client_key_pem", "BUSBAR_CLIENT_KEY_PEM"},
	} {
		value, _ := setup.Configuration[source.key].(string)
		if value == "" && !tenant {
			// Cluster-owned configurations fall back to the provider environment.
			value = os.Getenv(source.env)
		}
		found = found || value != ""
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(value))
	}
	if !found {
		return nil
	}
	return h.Sum(nil)
}

// sensitiveDigest returns an HMAC-SHA256 of value, or "" without a key.
func sensitiveDigest(key []byte, value string) string {
	if len(key) == 0 {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))
}

var unescapeTerraformLiteral = strings.NewReplacer("$${", "${", "%%{", "%{")

func workspaceSensitiveDigest(mg xpresource.Managed, key []byte, allowIgnored bool) (string, error) {
	tr, ok := mg.(resource.Terraformed)
	if !ok || len(key) == 0 {
		return "", nil
	}
	kind := tr.GetTerraformResourceType()
	attribute := sensitiveInputAttribute(kind)
	if attribute == "" {
		return "", nil
	}
	raw, err := os.ReadFile(filepath.Join(workspaceDir(tr), mainFilename)) //nolint:gosec // path is inside the managed resource's UID workspace
	if err != nil {
		return "", err
	}
	var main struct {
		Resource map[string]map[string]map[string]any `json:"resource"`
	}
	if err := json.Unmarshal(raw, &main); err != nil {
		return "", errors.New("cannot decode Terraform workspace configuration")
	}
	desired := main.Resource[kind][terraformLabel(mg.GetName())]
	if !allowIgnored && lifecycleIgnoresAttribute(desired, attribute) {
		return "", nil
	}
	value, ok := desired[attribute].(string)
	if !ok {
		return "", nil
	}
	// Hash the exact input passed to Terraform, even if its Secret has
	// changed again since this workspace was prepared.
	return sensitiveDigest(key, unescapeTerraformLiteral.Replace(value)), nil
}

func (e *externalClient) recordAppliedSensitiveDigest(ctx context.Context, mg xpresource.Managed, allowIgnored bool) error {
	digest, err := workspaceSensitiveDigest(mg, e.digestKey, allowIgnored)
	if err != nil {
		return fmt.Errorf("read applied sensitive input: %w", err)
	}
	if digest == "" || mg.GetAnnotations()[appliedSensitiveDigestAnnotation] == digest {
		return nil
	}
	if err := e.patchAnnotationsWithRetry(ctx, mg, map[string]string{appliedSensitiveDigestAnnotation: digest}); err != nil {
		return fmt.Errorf("record applied sensitive input: %w", err)
	}
	return nil
}

func (e *externalClient) patchAnnotationsWithRetry(ctx context.Context, mg xpresource.Managed, annotations map[string]string) error {
	return e.patchAnnotationsFromBaseWithRetry(ctx, mg, mg, annotations)
}

// patchAnnotationsFromBaseWithRetry adds annotations through an optimistic-lock
// patch from base. After a conflict it patches a fresh read but leaves the
// resourceVersion of mg, whose spec may be stale, so a later full Update of mg
// conflicts instead of reverting concurrent edits.
func (e *externalClient) patchAnnotationsFromBaseWithRetry(ctx context.Context, base, mg xpresource.Managed, annotations map[string]string) error {
	patchFrom := func(from xpresource.Managed, advanceVersion bool) error {
		if e.kube != nil {
			updated := from.DeepCopyObject().(xpresource.Managed)
			meta.AddAnnotations(updated, annotations)
			patch := client.MergeFromWithOptions(from, client.MergeFromWithOptimisticLock{})
			if err := e.kube.Patch(ctx, updated, patch); err != nil {
				return err
			}
			if advanceVersion {
				mg.SetResourceVersion(updated.GetResourceVersion())
			}
		}
		meta.AddAnnotations(mg, annotations)
		return nil
	}
	err := patchFrom(base, true)
	if !apierrors.IsConflict(err) || e.kube == nil {
		return err
	}
	fresh, ok := mg.DeepCopyObject().(xpresource.Managed)
	if !ok {
		return err
	}
	if getErr := e.kube.Get(ctx, client.ObjectKeyFromObject(mg), fresh); getErr != nil {
		return getErr
	}
	// Do not advance mg's resourceVersion after patching a fresher copy: keeping
	// the stale version ensures the runtime's next full-object Update conflicts,
	// re-reads, and merges instead of silently overwriting concurrent spec edits.
	return patchFrom(fresh, false)
}

func (e *externalClient) deleteAnnotationsWithRetry(ctx context.Context, mg xpresource.Managed, keys ...string) error {
	if e.kube == nil {
		meta.RemoveAnnotations(mg, keys...)
		return nil
	}
	patchOnce := func(base xpresource.Managed, advanceVersion bool) error {
		updated := base.DeepCopyObject().(xpresource.Managed)
		meta.RemoveAnnotations(updated, keys...)
		patch := client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})
		if err := e.kube.Patch(ctx, updated, patch); err != nil {
			return err
		}
		if advanceVersion {
			mg.SetResourceVersion(updated.GetResourceVersion())
		}
		meta.RemoveAnnotations(mg, keys...)
		return nil
	}
	err := patchOnce(mg, true)
	if !apierrors.IsConflict(err) {
		return err
	}
	fresh, ok := mg.DeepCopyObject().(xpresource.Managed)
	if !ok {
		return err
	}
	if getErr := e.kube.Get(ctx, client.ObjectKeyFromObject(mg), fresh); getErr != nil {
		return getErr
	}
	return patchOnce(fresh, false)
}

func (e *externalClient) Delete(ctx context.Context, mg xpresource.Managed) (managed.ExternalDelete, error) {
	defer useEffectiveManagementPolicies(mg, e.managementPoliciesEnabled)()
	defer clearWorkspaceExit(mg)
	policies := mg.GetManagementPolicies()
	if (!e.managementPoliciesEnabled && isLegacyOrphan(mg)) ||
		(isReadOrDeleteOnly(mg) && !slices.Contains(policies, xpv1.ManagementActionDelete)) {
		return managed.ExternalDelete{}, errors.New("management policies do not permit deletion")
	}
	tr, ok := mg.(resource.Terraformed)
	if !ok {
		return managed.ExternalDelete{}, errors.New("expected terraformed resource")
	}
	state, err := readState(filepath.Join(workspaceDir(mg), stateFilename))
	if err != nil {
		return managed.ExternalDelete{}, err
	}
	if meta.GetExternalName(mg) == "" {
		return e.deleteInterruptedCreate(ctx, mg, tr, state)
	}
	if !stateMatchesIdentity(state, tr) {
		return managed.ExternalDelete{}, errors.New("terraform state does not match the external name for deletion")
	}
	return e.ExternalClient.Delete(ctx, mg)
}

func (e *externalClient) deleteInterruptedCreate(ctx context.Context, mg xpresource.Managed, tr resource.Terraformed, state *tfjson.StateV4) (managed.ExternalDelete, error) {
	id := stateIdentity(state, tr.GetTerraformResourceType())
	if !hasCreateMarker(mg) || id == "" {
		return managed.ExternalDelete{}, nil
	}
	if err := e.patchAnnotationsWithRetry(ctx, mg, map[string]string{meta.AnnotationKeyExternalName: id}); err != nil {
		return managed.ExternalDelete{}, fmt.Errorf("persist recovered external name before deleting the recorded key: %w", err)
	}
	deletion, err := e.ExternalClient.Delete(ctx, mg)
	if err != nil || mg.GetAnnotations()[createOutcomeUnknownAnnotation] == "" {
		return deletion, err
	}
	if err := e.deleteAnnotationsWithRetry(ctx, mg, createOutcomeUnknownAnnotation, meta.AnnotationKeyExternalName); err != nil {
		return deletion, fmt.Errorf("clear %s and %s annotations after deleting the recorded key: %w", createOutcomeUnknownAnnotation, meta.AnnotationKeyExternalName, err)
	}
	return deletion, nil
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

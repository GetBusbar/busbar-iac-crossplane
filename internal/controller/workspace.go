package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"syscall"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/feature"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/config"
	"github.com/crossplane/upjet/v2/pkg/resource"
	tfjson "github.com/crossplane/upjet/v2/pkg/resource/json"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	kexec "k8s.io/utils/exec"

	clusterv1alpha1 "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/busbar/v1alpha1"
	namespacedv1alpha1 "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/busbar/v1alpha1"
	"github.com/GetBusbar/busbar-iac-crossplane/internal/clients"
)

const (
	virtualKeyKind       = "busbar_virtual_key"
	configExternalName   = "config"
	documentAttribute    = "document"
	settingsAttribute    = "settings"
	stateFilename        = "terraform.tfstate"
	mainFilename         = "main.tf.json"
	configKind           = "busbar_config"
	hookKind             = "busbar_hook"
	terraformNoInput     = "-input=false"
	terraformResourceKey = "resource"
	legacyAWSAccessKey   = "aws_access_key_id"
	legacyAWSSecretKey   = "aws_secret_access_key"
	issuedPublicID       = "issued_public_id"
	issuedSecret         = "issued_secret"
)

// WorkspaceStore generates and initializes synchronous Terraform workspaces.
type WorkspaceStore struct {
	log              logging.Logger
	flags            *feature.Flags
	disableCLI       bool
	providerSetup    *terraform.Setup
	providerVariants []string
}

func NewWorkspaceStore(log logging.Logger, flags *feature.Flags) *WorkspaceStore {
	return &WorkspaceStore{log: log, flags: flags}
}

func (s *WorkspaceStore) withProviderVariants(setup terraform.Setup, variants []string) *WorkspaceStore {
	copied := *s
	copied.providerSetup = &setup
	copied.providerVariants = variants
	return &copied
}

// DisableCLI enables file production without Terraform subprocesses in tests.
func (s *WorkspaceStore) DisableCLI() {
	s.disableCLI = true
}

func workspaceDir(obj xpresource.Object) string {
	return filepath.Join(os.TempDir(), string(obj.GetUID()))
}

func (s *WorkspaceStore) Remove(obj xpresource.Object) error {
	if obj.GetUID() == "" {
		return errors.New("workspace requires a resource UID")
	}
	dir := workspaceDir(obj)
	clients.ClearTerraformExit(dir)
	return os.RemoveAll(dir)
}

func (s *WorkspaceStore) Workspace(ctx context.Context, secrets resource.SecretClient, tr resource.Terraformed, setup terraform.Setup, cfg *config.Resource) (*terraform.Workspace, error) {
	dir, extraSecrets, err := s.prepareWithSecrets(ctx, secrets, tr, setup, cfg)
	if err != nil {
		return nil, err
	}
	proxy := setup.ClientMetadata[clients.NamespaceOwned]
	executor := clients.TerraformExecutor(proxy)
	if !s.disableCLI {
		cacheKey := setup.Requirement.Source + "\n" + setup.Requirement.Version
		if err := initialize(ctx, func(ctx context.Context, dir string, upgrade bool) ([]byte, error) {
			return clients.RunTerraformInit(ctx, dir, proxy, upgrade)
		}, dir, cacheKey); err != nil {
			return nil, err
		}
	}
	var filter func(string) string
	if s.providerVariants != nil && s.providerSetup != nil && reflect.DeepEqual(s.providerSetup.Configuration, setup.Configuration) {
		if len(extraSecrets) == 0 {
			filter = newOutputFilter(s.providerVariants)
		} else {
			filter = newOutputFilter(extendRedactionVariants(s.providerVariants, extraSecrets))
		}
	} else {
		filter = terraformOutputFilter(setup, extraSecrets...)
	}
	return terraform.NewWorkspace(dir, terraform.WithLogger(s.log), terraform.WithExecutor(executor), terraform.WithFilterFn(filter)), nil
}

func newOutputFilter(variants []string) func(string) string {
	return func(output string) string {
		output = stripDiagnosticSnippets(output)
		for _, v := range variants {
			output = strings.ReplaceAll(output, v, "REDACTED")
		}
		return output
	}
}

func terraformOutputFilter(setup terraform.Setup, extraSecrets ...string) func(string) string {
	return newOutputFilter(collectRedactionVariants(setup, extraSecrets))
}

func addRedactionEncodings(seen map[string]struct{}, literal string) {
	if literal == "" {
		return
	}
	seen[literal] = struct{}{}
	bases := []string{literal}
	if escaped := clients.EscapeTerraformTemplate(literal); escaped != "" && escaped != literal {
		seen[escaped] = struct{}{}
		bases = append(bases, escaped)
	}
	for _, base := range bases {
		for _, htmlEscape := range []bool{true, false} {
			lvl1 := jsonStringInner(base, htmlEscape)
			if lvl1 == "" {
				continue
			}
			seen[lvl1] = struct{}{}
			if lvl2 := jsonStringInner(lvl1, true); lvl2 != "" {
				seen[lvl2] = struct{}{}
			}
			if lvl2 := jsonStringInner(lvl1, false); lvl2 != "" {
				seen[lvl2] = struct{}{}
			}
		}
	}
}

func collectProviderRedactionVariants(setup terraform.Setup) []string {
	seen := make(map[string]struct{})
	for _, value := range setup.Configuration {
		if literal, ok := value.(string); ok {
			addRedactionEncodings(seen, literal)
		}
	}
	return sortRedactionVariants(seen)
}

func extendRedactionVariants(providerVariants, extraSecrets []string) []string {
	seen := make(map[string]struct{}, len(providerVariants)+len(extraSecrets)*4)
	for _, v := range providerVariants {
		seen[v] = struct{}{}
	}
	for _, secret := range extraSecrets {
		addRedactionEncodings(seen, secret)
	}
	return sortRedactionVariants(seen)
}

func collectRedactionVariants(setup terraform.Setup, extraSecrets []string) []string {
	seen := make(map[string]struct{})
	for _, value := range setup.Configuration {
		if literal, ok := value.(string); ok {
			addRedactionEncodings(seen, literal)
		}
	}
	for _, secret := range extraSecrets {
		addRedactionEncodings(seen, secret)
	}
	return sortRedactionVariants(seen)
}

func sortRedactionVariants(seen map[string]struct{}) []string {
	variants := make([]string, 0, len(seen))
	for v := range seen {
		variants = append(variants, v)
	}
	// Replace longest variants first so double-escaped and full literals win over substrings.
	sort.Slice(variants, func(i, j int) bool {
		if len(variants[i]) != len(variants[j]) {
			return len(variants[i]) > len(variants[j])
		}
		return variants[i] < variants[j]
	})
	return variants
}

func jsonStringInner(s string, escapeHTML bool) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(escapeHTML)
	if err := enc.Encode(s); err != nil {
		return ""
	}
	b := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if len(b) < 2 {
		return ""
	}
	return string(b[1 : len(b)-1])
}

// stripDiagnosticSnippets removes diagnostic.snippet from Terraform -json log
// lines so a single-line main.tf.json quote never dumps credentials or secrets.
func stripDiagnosticSnippets(output string) string {
	if !strings.Contains(output, `"snippet"`) {
		return output
	}
	lines := strings.Split(output, "\n")
	changed := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "{") || !strings.Contains(trimmed, `"snippet"`) {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
			continue
		}
		diag, ok := obj["diagnostic"].(map[string]any)
		if !ok {
			continue
		}
		if _, hasSnippet := diag["snippet"]; !hasSnippet {
			continue
		}
		delete(diag, "snippet")
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(obj); err != nil {
			continue
		}
		lines[i] = strings.TrimSuffix(buf.String(), "\n")
		changed = true
	}
	if !changed {
		return output
	}
	return strings.Join(lines, "\n")
}

func (s *WorkspaceStore) prepare(ctx context.Context, secrets resource.SecretClient, original resource.Terraformed, setup terraform.Setup, cfg *config.Resource) (string, error) {
	dir, _, err := s.prepareWithSecrets(ctx, secrets, original, setup, cfg)
	return dir, err
}

func (s *WorkspaceStore) prepareWithSecrets(ctx context.Context, secrets resource.SecretClient, original resource.Terraformed, setup terraform.Setup, cfg *config.Resource) (string, []string, error) {
	if original.GetUID() == "" {
		return "", nil, errors.New("workspace requires a resource UID")
	}
	tr, ok := original.DeepCopyObject().(resource.Terraformed)
	if !ok {
		return "", nil, errors.New("cannot copy terraformed resource")
	}
	tr.SetName(terraformLabel(tr.GetName()))
	clearOverlappingInitParameters(tr)
	defer useEffectiveManagementPolicies(tr, s.flags.Enabled(feature.EnableBetaManagementPolicies))()
	if !s.flags.Enabled(feature.EnableBetaManagementPolicies) {
		clearSensitiveInit(tr)
	}
	if meta.WasDeleted(tr) {
		clearDeletionSecrets(tr)
	}
	dir := workspaceDir(tr)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	secretClient := workspaceSecretClient(secrets, tr)
	_, hasID := cfg.TerraformResource.Schema["id"]
	producer, err := terraform.NewFileProducer(ctx, secretClient, dir, tr, setup, cfg, terraform.WithFileProducerFeatures(s.flags), terraform.WithHasIDAttribute(hasID))
	if err != nil {
		return "", nil, err
	}
	if err := prepareState(ctx, producer, original); err != nil {
		return "", nil, err
	}
	if err := writeMainTF(dir, producer); err != nil {
		return "", nil, err
	}
	return dir, extractResourceSensitiveValues(producer), nil
}

func workspaceSecretClient(secrets resource.SecretClient, tr resource.Terraformed) resource.SecretClient {
	if meta.WasDeleted(tr) {
		return secrets
	}
	if reqRef := activeForProviderSecretRef(tr); reqRef != nil {
		return &strictSecretClient{SecretClient: secrets, required: *reqRef}
	}
	return secrets
}

func extractResourceSensitiveValues(producer *terraform.FileProducer) []string {
	kind := producer.Resource.GetTerraformResourceType()
	attribute := sensitiveInputAttribute(kind)
	if attribute == "" {
		return nil
	}
	main, _ := producer.BuildMainTF()[terraformResourceKey].(map[string]any)
	instances, _ := main[kind].(map[string]any)
	desired, _ := instances[producer.Resource.GetName()].(map[string]any)
	val, ok := desired[attribute].(string)
	if !ok || val == "" {
		return nil
	}
	// BuildMainTF returns the raw value; only writeMainTF escapes it.
	return []string{val}
}

func activeForProviderSecretRef(tr resource.Terraformed) *xpv1.SecretKeySelector {
	switch obj := tr.(type) {
	case *clusterv1alpha1.Hook:
		return obj.Spec.ForProvider.SettingsSecretRef
	case *namespacedv1alpha1.Hook:
		return localSecretKeySelector(obj.GetNamespace(), obj.Spec.ForProvider.SettingsSecretRef)
	case *clusterv1alpha1.Config:
		return obj.Spec.ForProvider.DocumentSecretRef
	case *namespacedv1alpha1.Config:
		return localSecretKeySelector(obj.GetNamespace(), obj.Spec.ForProvider.DocumentSecretRef)
	default:
		return nil
	}
}

func localSecretKeySelector(namespace string, sel *xpv1.LocalSecretKeySelector) *xpv1.SecretKeySelector {
	if sel == nil {
		return nil
	}
	return &xpv1.SecretKeySelector{
		SecretReference: xpv1.SecretReference{Namespace: namespace, Name: sel.Name},
		Key:             sel.Key,
	}
}

// strictSecretClient turns missing Secrets or absent keys for active forProvider
// references into explicit non-NotFound errors so Upjet does not silently
// substitute an empty string.
type strictSecretClient struct {
	resource.SecretClient
	required xpv1.SecretKeySelector
}

func (c *strictSecretClient) GetSecretValue(ctx context.Context, sel xpv1.SecretKeySelector) ([]byte, error) {
	if sel != c.required {
		return c.SecretClient.GetSecretValue(ctx, sel)
	}
	val, err := c.SecretClient.GetSecretValue(ctx, sel)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("referenced Secret %s/%s (key %q) not found", sel.Namespace, sel.Name, sel.Key)
		}
		return nil, err
	}
	if val == nil {
		return nil, fmt.Errorf("referenced Secret %s/%s is missing key %q", sel.Namespace, sel.Name, sel.Key)
	}
	return val, nil
}

func clearOverlappingInitParameters(tr resource.Terraformed) {
	switch obj := tr.(type) {
	case *clusterv1alpha1.Config:
		clearExplicitForProviderFields(&obj.Spec.ForProvider, &obj.Spec.InitProvider)
	case *namespacedv1alpha1.Config:
		clearExplicitForProviderFields(&obj.Spec.ForProvider, &obj.Spec.InitProvider)
	case *clusterv1alpha1.Hook:
		clearExplicitForProviderFields(&obj.Spec.ForProvider, &obj.Spec.InitProvider)
	case *namespacedv1alpha1.Hook:
		clearExplicitForProviderFields(&obj.Spec.ForProvider, &obj.Spec.InitProvider)
	case *clusterv1alpha1.VirtualKey:
		clearExplicitForProviderFields(&obj.Spec.ForProvider, &obj.Spec.InitProvider)
	case *namespacedv1alpha1.VirtualKey:
		clearExplicitForProviderFields(&obj.Spec.ForProvider, &obj.Spec.InitProvider)
	}
}

func clearExplicitForProviderFields(forProvider, initProvider any) {
	explicit := reflect.ValueOf(forProvider).Elem()
	initial := reflect.ValueOf(initProvider).Elem()
	for i := range initial.NumField() {
		field := explicit.FieldByName(initial.Type().Field(i).Name)
		if k := field.Kind(); (k == reflect.Pointer || k == reflect.Map || k == reflect.Slice) && !field.IsNil() {
			initial.Field(i).SetZero()
		}
	}
}

var errCorruptTerraformState = errors.New("corrupt terraform state")

// original keeps the Kubernetes metadata.name. producer.Resource carries the
// Terraform-label copy, which legacy Hook external names never used.
func prepareState(ctx context.Context, producer *terraform.FileProducer, original resource.Terraformed) error {
	tr := producer.Resource
	path := filepath.Join(producer.Dir, stateFilename)
	externalName := meta.GetExternalName(tr)
	canReset := externalName != "" || (!hasCreateMarker(tr) && tr.GetAnnotations()[createOutcomeUnknownAnnotation] == "" && (meta.WasDeleted(tr) || isReadOrDeleteOnly(tr)))
	state, err := readOrResetState(path, canReset)
	if err != nil {
		return err
	}
	if err := validateExternalName(original, externalName); err != nil {
		return err
	}
	if canReuseState(state, tr, externalName) {
		return clearRecoveredTaint(path, state, tr, externalName)
	}
	state = tfjson.NewStateV4()
	state.TerraformVersion = producer.Setup.Version
	state.Lineage = string(tr.GetUID())
	if err := writeJSON(path, state); err != nil {
		return err
	}
	return seedWorkspaceState(ctx, path, externalName, producer)
}

func validateExternalName(tr resource.Terraformed, externalName string) error {
	if externalName == "" {
		return nil
	}
	switch tr.GetTerraformResourceType() {
	case configKind:
		if externalName != configExternalName {
			return errors.New("config adoption requires external-name: config")
		}
	case hookKind:
		return validateNamespacedHookExternalName(tr, externalName)
	}
	return nil
}

func validateNamespacedHookExternalName(tr resource.Terraformed, externalName string) error {
	ns := tr.GetNamespace()
	if ns == "" {
		return nil
	}
	ann := tr.GetAnnotations()
	if ann[hookAdoptAnnotation] == "true" || strings.HasPrefix(externalName, ns+".") {
		return nil
	}
	if isLegacyManagedHookName(tr, externalName, ns, ann) {
		return nil
	}
	return errors.New("namespaced Hook external-name must start with '<namespace>.' or set busbar.crossplane.io/adopt-existing-hook=true")
}

func isLegacyManagedHookName(tr resource.Terraformed, externalName, ns string, ann map[string]string) bool {
	if ann[meta.AnnotationKeyExternalCreateSucceeded] != "" {
		return externalName == tr.GetName() || externalName == ns+"-"+tr.GetName()
	}
	return tr.GetCondition(xpv1.TypeReady).Status == corev1.ConditionTrue && externalName == tr.GetName()
}

func seedWorkspaceState(ctx context.Context, path, externalName string, producer *terraform.FileProducer) error {
	tr := producer.Resource
	if externalName == "" || meta.WasDeleted(tr) || isReadOrDeleteOnly(tr) {
		return nil
	}
	if err := producer.EnsureTFState(ctx, externalName); err != nil {
		return joinStateCleanupError(err, path)
	}
	if err := repairReconstructedState(path, producer); err != nil {
		return joinStateCleanupError(err, path)
	}
	return nil
}

func joinStateCleanupError(err error, path string) error {
	if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return errors.Join(err, rmErr)
	}
	return err
}

func canReuseState(state *tfjson.StateV4, tr resource.Terraformed, externalName string) bool {
	id := stateIdentity(state, tr.GetTerraformResourceType())
	return id != "" && (id == externalName || (externalName == "" && (!meta.WasDeleted(tr) || hasCreateMarker(tr))))
}

// clearRecoveredTaint removes Terraform's tainted status from a reused state
// once the resource has a confirmed external name and no unknown create outcome.
// Without this, upjet's prevent_destroy blocks every subsequent plan on a
// recovered create.
func clearRecoveredTaint(path string, state *tfjson.StateV4, tr resource.Terraformed, externalName string) error {
	if state == nil || externalName == "" || tr.GetAnnotations()[createOutcomeUnknownAnnotation] != "" {
		return nil
	}
	changed := false
	for i := range state.Resources {
		for j := range state.Resources[i].Instances {
			if state.Resources[i].Instances[j].Status == "tainted" {
				state.Resources[i].Instances[j].Status = ""
				changed = true
			}
		}
	}
	if !changed {
		return nil
	}
	return writeJSON(path, state)
}

func repairReconstructedState(path string, producer *terraform.FileProducer) error {
	tr := producer.Resource
	kind := tr.GetTerraformResourceType()
	recorded := tr.GetAnnotations()[appliedSensitiveDigestAnnotation]
	if kind != virtualKeyKind && sensitiveInputAttribute(kind) == "" {
		return nil
	}
	state, err := readState(path)
	if err != nil {
		return err
	}
	var attrs map[string]any
	if err := tfjson.JSParser.Unmarshal(state.GetAttributes(), &attrs); err != nil {
		return err
	}
	if kind == virtualKeyKind {
		if !migrateSigV4Attributes(attrs) {
			return nil
		}
	} else if !markSensitiveRotation(attrs, producer, recorded) {
		return nil
	}
	raw, err := tfjson.JSParser.Marshal(attrs)
	if err != nil {
		return err
	}
	state.Resources[0].Instances[0].AttributesRaw = raw
	return writeJSON(path, state)
}

func migrateSigV4Attributes(attrs map[string]any) bool {
	// Upjet reads both cluster and local connection Secret references via
	// GetSecretData and copies attribute.* keys into the reconstructed state.
	public, hasPublic := attrs[legacyAWSAccessKey]
	secret, hasSecret := attrs[legacyAWSSecretKey]
	if !hasPublic && !hasSecret {
		return false
	}
	migratedPublic := migrateStringAttribute(attrs, issuedPublicID, public)
	migratedSecret := migrateStringAttribute(attrs, issuedSecret, secret)
	if issue, _ := attrs["issue"].(string); issue == "" && (migratedPublic || migratedSecret) {
		attrs["issue"] = "sigv4"
	}
	delete(attrs, legacyAWSAccessKey)
	delete(attrs, legacyAWSSecretKey)
	return true
}

func migrateStringAttribute(attrs map[string]any, key string, legacy any) bool {
	value, _ := legacy.(string)
	current, _ := attrs[key].(string)
	if value == "" || current != "" {
		return false
	}
	attrs[key] = value
	return true
}

func markSensitiveRotation(attrs map[string]any, producer *terraform.FileProducer, recorded string) bool {
	kind := producer.Resource.GetTerraformResourceType()
	main := producer.BuildMainTF()[terraformResourceKey].(map[string]any)
	instances := main[kind].(map[string]any)
	desired := instances[producer.Resource.GetName()].(map[string]any)
	attribute := sensitiveInputAttribute(kind)
	if lifecycleIgnoresAttribute(desired, attribute) {
		return false
	}
	value, ok := desired[attribute].(string)
	if !ok {
		return false
	}
	// A missing digest or key means the prior value is unknown, just like a mismatch.
	if digest := sensitiveDigest(sensitiveDigestKey(producer.Setup), value); digest != "" && digest == recorded {
		return false
	}
	attrs[attribute] = sensitiveRotationSentinel(value)
	return true
}

func lifecycleIgnoresAttribute(desired map[string]any, attribute string) bool {
	lifecycle, _ := desired["lifecycle"].(map[string]any)
	if lifecycle == nil {
		return false
	}
	switch raw := lifecycle["ignore_changes"].(type) {
	case []string:
		for _, item := range raw {
			if item == attribute {
				return true
			}
		}
	case []any:
		for _, item := range raw {
			if s, ok := item.(string); ok && s == attribute {
				return true
			}
		}
	}
	return false
}

// Keep the sentinel distinct even if the provider compares JSON structurally.
func sensitiveRotationSentinel(desired string) string {
	const key = "busbar.crossplane.io/pending-secret-rotation"
	var object map[string]any
	if json.Unmarshal([]byte(desired), &object) == nil && object[key] == true {
		return `{"` + key + `":false}`
	}
	return `{"` + key + `":true}`
}

func stateIdentity(state *tfjson.StateV4, kind string) string {
	// Destroy acts on every instance. A workspace can address only one.
	if state == nil || len(state.Resources) != 1 || len(state.Resources[0].Instances) != 1 {
		return ""
	}
	// The Hook Terraform schema uses name as its identity and has no id
	// attribute. VirtualKeys and Config use the provider-assigned id.
	key := "id"
	if kind == hookKind {
		key = "name"
	}
	var attrs map[string]any
	if tfjson.JSParser.Unmarshal(state.GetAttributes(), &attrs) != nil {
		return ""
	}
	id, _ := attrs[key].(string)
	return id
}

func stateMatchesIdentity(state *tfjson.StateV4, tr resource.Terraformed) bool {
	id := meta.GetExternalName(tr)
	return id != "" && stateIdentity(state, tr.GetTerraformResourceType()) == id
}

// Reuse the exact configuration that minted the key, changing only its destroy
// guard. The caller restores the guard as soon as synchronous destroy returns.
func allowUnpublishedKeyDestroy(tr resource.Terraformed) (func() error, error) {
	dir := workspaceDir(tr)
	state, err := readState(filepath.Join(dir, stateFilename))
	if err != nil {
		return nil, err
	}
	if !stateMatchesIdentity(state, tr) {
		return nil, errors.New("terraform state does not match the newly minted key's external name")
	}
	path := filepath.Join(dir, mainFilename)
	raw, err := os.ReadFile(path) //nolint:gosec // path is inside the managed resource's UID workspace
	if err != nil {
		return nil, err
	}
	var main map[string]any
	if err := tfjson.JSParser.Unmarshal(raw, &main); err != nil {
		return nil, err
	}
	resources, _ := main[terraformResourceKey].(map[string]any)
	instances, _ := resources[tr.GetTerraformResourceType()].(map[string]any)
	params, _ := instances[terraformLabel(tr.GetName())].(map[string]any)
	lifecycle, _ := params["lifecycle"].(map[string]any)
	if lifecycle["prevent_destroy"] != true {
		return nil, errors.New("expected a protected VirtualKey workspace for rollback")
	}
	lifecycle["prevent_destroy"] = false
	if err := writeJSON(path, main); err != nil {
		return nil, err
	}
	return func() error {
		lifecycle["prevent_destroy"] = true
		return writeJSON(path, main)
	}, nil
}

func readOrResetState(path string, canReset bool) (*tfjson.StateV4, error) {
	state, err := readState(path)
	if canReset && errors.Is(err, errCorruptTerraformState) {
		if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return nil, errors.Join(err, rmErr)
		}
		return tfjson.NewStateV4(), nil
	}
	return state, err
}

func readState(path string) (*tfjson.StateV4, error) {
	state := tfjson.NewStateV4()
	data, err := os.ReadFile(path) //nolint:gosec // path is the state file of the managed resource's UID workspace
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return nil, err
	}
	if err := tfjson.JSParser.Unmarshal(data, state); err != nil {
		return nil, fmt.Errorf("%w: %w", errCorruptTerraformState, err)
	}
	return state, nil
}

func writeMainTF(dir string, producer *terraform.FileProducer) error {
	main := producer.BuildMainTF()
	if isReadOrDeleteOnly(producer.Resource) {
		resources := main[terraformResourceKey].(map[string]any)
		instances := resources[producer.Resource.GetTerraformResourceType()].(map[string]any)
		params := instances[producer.Resource.GetName()].(map[string]any)
		if err := fillRequiredReadParameters(producer.Config.TerraformResource.Schema, params); err != nil {
			return err
		}
	}
	main["provider"] = terraformLiterals(main["provider"])
	main[terraformResourceKey] = terraformLiterals(main[terraformResourceKey])
	return writeJSON(filepath.Join(dir, mainFilename), main)
}

// Both import and refresh-only load the resource configuration. These values
// satisfy required arguments for reads and destroys, without entering apply plans.
func fillRequiredReadParameters(attributes map[string]*schema.Schema, params map[string]any) error { //nolint:gocyclo // select schema-compatible values in one place
	for name, attr := range attributes {
		if !attr.Required || params[name] != nil {
			continue
		}
		switch attr.Type {
		case schema.TypeString:
			switch name {
			case "kind":
				params[name] = "tap"
			case documentAttribute:
				params[name] = "{}"
			default:
				params[name] = "observe-only"
			}
		case schema.TypeInt, schema.TypeFloat:
			params[name] = 0
		case schema.TypeBool:
			params[name] = false
		case schema.TypeList, schema.TypeSet:
			params[name] = []any{}
		case schema.TypeMap:
			params[name] = map[string]any{}
		case schema.TypeInvalid:
			return fmt.Errorf("unsupported required terraform argument %q for observation", name)
		default:
			return fmt.Errorf("unsupported required terraform argument %q for observation", name)
		}
	}
	return nil
}

func writeJSON(path string, value any) error {
	data, err := tfjson.JSParser.Marshal(value)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".terraform-json-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name()) //nolint:errcheck // renamed on success
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func terraformLiterals(value any) any {
	switch v := value.(type) {
	case string:
		return clients.EscapeTerraformTemplate(v)
	case terraform.ProviderConfiguration:
		return terraformLiterals(map[string]any(v))
	case map[string]any:
		result := make(map[string]any, len(v))
		for k, element := range v {
			result[clients.EscapeTerraformTemplate(k)] = terraformLiterals(element)
		}
		return result
	case []any:
		result := make([]any, len(v))
		for i, element := range v {
			result[i] = terraformLiterals(element)
		}
		return result
	case []string:
		result := make([]string, len(v))
		for i, element := range v {
			result[i] = clients.EscapeTerraformTemplate(element)
		}
		return result
	default:
		return value
	}
}

var terraformIdentifier = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]*$`)

func terraformLabel(name string) string {
	if terraformIdentifier.MatchString(name) {
		return name
	}
	return fmt.Sprintf("_resource_%x", sha256.Sum256([]byte(name)))
}

func initialize(ctx context.Context, run func(context.Context, string, bool) ([]byte, error), dir, version string) error {
	path := filepath.Join(dir, ".busbar-provider-version")
	current, err := os.ReadFile(path) //nolint:gosec // path is inside the managed resource's UID workspace
	if err == nil && string(current) == version {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	upgrade := err == nil
	if output, err := run(ctx, dir, upgrade); err != nil {
		if cause := ctx.Err(); cause != nil {
			return fmt.Errorf("%s: %w", summarizeTerraformInitError(nil, cause), cause)
		}
		return fmt.Errorf("initialize Terraform workspace: %s", summarizeTerraformInitError(output, err))
	}
	return os.WriteFile(path, []byte(version), 0o600)
}

func summarizeTerraformInitError(output []byte, err error) string {
	switch {
	case errors.Is(err, osexec.ErrNotFound), errors.Is(err, kexec.ErrExecutableNotFound), errors.Is(err, os.ErrNotExist):
		return "terraform executable not found"
	case errors.Is(err, os.ErrPermission):
		return "terraform executable permission denied"
	case errors.Is(err, context.DeadlineExceeded):
		return "terraform init timed out"
	case errors.Is(err, context.Canceled):
		return "terraform init canceled"
	}
	var exitErr kexec.ExitError
	var processExitErr *osexec.ExitError
	if len(output) == 0 && !errors.As(err, &exitErr) && !errors.As(err, &processExitErr) {
		var errno syscall.Errno
		if errors.As(err, &errno) {
			return "could not launch terraform executable: " + errno.Error()
		}
		return "could not launch terraform executable"
	}
	return initFailureCategory(string(output))
}

func initFailureCategory(output string) string {
	diagnostic := strings.ToLower(output)
	switch {
	case strings.Contains(diagnostic, "no available releases match"), strings.Contains(diagnostic, "does not match configured version constraint"):
		return "provider version does not match the required constraint"
	case strings.Contains(diagnostic, "was not found in any of the search locations"), strings.Contains(diagnostic, "cannot search"), strings.Contains(diagnostic, "failed to find provider"):
		return "provider plugin or filesystem mirror is missing or unavailable"
	case strings.Contains(diagnostic, "failed to query available provider packages"), strings.Contains(diagnostic, "failed to install provider"):
		return "provider plugin could not be installed"
	default:
		return "terraform init subprocess failed"
	}
}

func runTerraform(ctx context.Context, executor kexec.Interface, dir string, args ...string) ([]byte, error) {
	cmd := executor.CommandContext(ctx, "terraform", args...) //nolint:gosec // fixed terraform binary and internally constructed arguments
	cmd.SetEnv(os.Environ())
	cmd.SetDir(dir)
	return cmd.CombinedOutput()
}

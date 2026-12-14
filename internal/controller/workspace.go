package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/crossplane/crossplane-runtime/v2/pkg/feature"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/config"
	"github.com/crossplane/upjet/v2/pkg/resource"
	tfjson "github.com/crossplane/upjet/v2/pkg/resource/json"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	kexec "k8s.io/utils/exec"

	"github.com/GetBusbar/busbar-iac-crossplane/internal/clients"
)

const (
	stateFilename    = "terraform.tfstate"
	mainFilename     = "main.tf.json"
	configKind       = "busbar_config"
	hookKind         = "busbar_hook"
	terraformNoInput = "-input=false"
)

// WorkspaceStore generates and initializes synchronous Terraform workspaces.
type WorkspaceStore struct {
	log        logging.Logger
	flags      *feature.Flags
	disableCLI bool
}

func NewWorkspaceStore(log logging.Logger, flags *feature.Flags) *WorkspaceStore {
	return &WorkspaceStore{log: log, flags: flags}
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
	return os.RemoveAll(workspaceDir(obj))
}

func (s *WorkspaceStore) Workspace(ctx context.Context, secrets resource.SecretClient, tr resource.Terraformed, setup terraform.Setup, cfg *config.Resource) (*terraform.Workspace, error) {
	dir, err := s.prepare(ctx, secrets, tr, setup, cfg)
	if err != nil {
		return nil, err
	}
	proxy := setup.ClientMetadata[clients.NamespaceOwned]
	executor := clients.TerraformExecutor(proxy)
	if !s.disableCLI {
		if err := initialize(ctx, executor, dir, setup.Requirement.Version); err != nil {
			return nil, err
		}
	}
	return terraform.NewWorkspace(dir, terraform.WithLogger(s.log), terraform.WithExecutor(executor), terraform.WithFilterFn(terraformOutputFilter(setup))), nil
}

func terraformOutputFilter(setup terraform.Setup) func(string) string {
	return func(output string) string {
		for _, value := range setup.Configuration {
			if literal, ok := value.(string); ok && literal != "" {
				output = strings.ReplaceAll(output, clients.EscapeTerraformTemplate(literal), "REDACTED")
				output = strings.ReplaceAll(output, literal, "REDACTED")
			}
		}
		return output
	}
}

func (s *WorkspaceStore) prepare(ctx context.Context, secrets resource.SecretClient, original resource.Terraformed, setup terraform.Setup, cfg *config.Resource) (string, error) {
	if original.GetUID() == "" {
		return "", errors.New("workspace requires a resource UID")
	}
	tr, ok := original.DeepCopyObject().(resource.Terraformed)
	if !ok {
		return "", errors.New("cannot copy terraformed resource")
	}
	tr.SetName(terraformLabel(tr.GetName()))
	defer useEffectiveManagementPolicies(tr, s.flags.Enabled(feature.EnableBetaManagementPolicies))()
	if !s.flags.Enabled(feature.EnableBetaManagementPolicies) {
		clearSensitiveInit(tr)
	}
	if meta.WasDeleted(tr) {
		clearDeletionSecrets(tr)
	}
	dir := workspaceDir(tr)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	_, hasID := cfg.TerraformResource.Schema["id"]
	producer, err := terraform.NewFileProducer(ctx, secrets, dir, tr, setup, cfg, terraform.WithFileProducerFeatures(s.flags), terraform.WithHasIDAttribute(hasID))
	if err != nil {
		return "", err
	}
	if err := prepareState(ctx, producer, tr, setup.Version); err != nil {
		return "", err
	}
	return dir, writeMainTF(dir, producer)
}

func prepareState(ctx context.Context, producer *terraform.FileProducer, tr resource.Terraformed, version string) error { //nolint:gocyclo // validate the cached identity before resetting or seeding state
	path := filepath.Join(producer.Dir, stateFilename)
	state, err := readState(path)
	if err != nil {
		return err
	}
	externalName := meta.GetExternalName(tr)
	if tr.GetTerraformResourceType() == configKind && externalName != "" && externalName != "config" {
		return errors.New("config adoption requires external-name: config")
	}
	if id := stateIdentity(state, tr.GetTerraformResourceType()); id != "" && (id == externalName || (externalName == "" && !meta.WasDeleted(tr))) {
		return nil
	}
	state = tfjson.NewStateV4()
	state.TerraformVersion = version
	state.Lineage = string(tr.GetUID())
	if err := writeJSON(path, state); err != nil {
		return err
	}
	if externalName != "" && !meta.WasDeleted(tr) && !isReadOrDeleteOnly(tr) {
		return producer.EnsureTFState(ctx, externalName)
	}
	return nil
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
	resources, _ := main["resource"].(map[string]any)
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

func readState(path string) (*tfjson.StateV4, error) {
	state := tfjson.NewStateV4()
	data, err := os.ReadFile(path) //nolint:gosec // path is the state file of the managed resource's UID workspace
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return nil, err
	}
	return state, tfjson.JSParser.Unmarshal(data, state)
}

func writeMainTF(dir string, producer *terraform.FileProducer) error {
	main := producer.BuildMainTF()
	if isReadOrDeleteOnly(producer.Resource) {
		resources := main["resource"].(map[string]any)
		instances := resources[producer.Resource.GetTerraformResourceType()].(map[string]any)
		params := instances[producer.Resource.GetName()].(map[string]any)
		if err := fillRequiredReadParameters(producer.Config.TerraformResource.Schema, params); err != nil {
			return err
		}
	}
	main["provider"] = terraformLiterals(main["provider"])
	main["resource"] = terraformLiterals(main["resource"])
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
			case "document":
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

func initialize(ctx context.Context, executor kexec.Interface, dir, version string) error {
	path := filepath.Join(dir, ".busbar-provider-version")
	current, err := os.ReadFile(path) //nolint:gosec // path is inside the managed resource's UID workspace
	if err == nil && string(current) == version {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	args := []string{"init", terraformNoInput}
	if err == nil {
		args = append(args, "-upgrade")
	}
	if _, err := runTerraform(ctx, executor, dir, args...); err != nil {
		return fmt.Errorf("initialize Terraform workspace: %w", err)
	}
	return os.WriteFile(path, []byte(version), 0o600)
}

func runTerraform(ctx context.Context, executor kexec.Interface, dir string, args ...string) ([]byte, error) {
	cmd := executor.CommandContext(ctx, "terraform", args...)
	cmd.SetEnv(os.Environ())
	cmd.SetDir(dir)
	return cmd.CombinedOutput()
}

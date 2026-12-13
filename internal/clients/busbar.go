package clients

import (
	"context"
	"encoding/json"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"unicode"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/errors"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/crossplane/upjet/v2/pkg/terraform"

	clusterv1beta1 "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/v1beta1"
	namespacedv1beta1 "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/v1beta1"
)

const (
	// error messages
	errNoProviderConfig      = "no providerConfigRef provided"
	errGetProviderConfig     = "cannot get referenced ProviderConfig"
	errTrackUsage            = "cannot track ProviderConfig usage"
	errExtractCredentials    = "cannot extract credentials"
	errUnmarshalCredentials  = "cannot unmarshal busbar credentials as JSON"
	errNamespacedCredentials = "credentials of a namespaced ProviderConfig must set endpoint and token"
	errNamespaceNotAllowed   = "namespace is not permitted to use ClusterProviderConfig"
	errNamespacedEndpoint    = "endpoint of a namespaced ProviderConfig is not permitted"

	// envAllowedEndpointHosts optionally restricts namespaced ProviderConfig
	// endpoints to a comma-separated list of exact hostnames or ".domain" suffixes.
	envAllowedEndpointHosts = "BUSBAR_ALLOWED_ENDPOINT_HOSTS"
)

var restrictedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
}

// keyEndpoint is the credentials key that names the Busbar API endpoint.
const keyEndpoint = "endpoint"

// TerraformSetupBuilder returns a function that builds Terraform provider setup configuration.
func TerraformSetupBuilder(version, providerSource, providerVersion string) terraform.SetupFn {
	return func(ctx context.Context, crClient client.Client, mg resource.Managed) (terraform.Setup, error) {
		ps := terraform.Setup{
			Version: version,
			Requirement: terraform.ProviderRequirement{
				Source:  providerSource,
				Version: providerVersion,
			},
		}

		pcSpec, namespaceOwned, err := resolveProviderConfig(ctx, crClient, mg)
		if err != nil {
			return terraform.Setup{}, errors.Wrap(err, "cannot resolve provider config")
		}

		// The Terraform provider fills an unset endpoint or token from the
		// provider pod's BUSBAR_ENDPOINT and BUSBAR_ADMIN_TOKEN. Only a
		// cluster-owned config may use that process-wide state, or the pod's
		// environment and filesystem as a credential source.
		if namespaceOwned && pcSpec.Credentials.Source != xpv1.CredentialsSourceSecret {
			return ps, errors.Errorf("credential source %s requires a cluster-scoped provider configuration", pcSpec.Credentials.Source)
		}

		if pcSpec.Credentials.Source == xpv1.CredentialsSourceNone {
			ps.Configuration = terraform.ProviderConfiguration{}
			return ps, nil
		}

		data, err := resource.CommonCredentialExtractor(ctx, pcSpec.Credentials.Source, crClient, pcSpec.Credentials.CommonCredentialSelectors)
		if err != nil {
			return ps, errors.Wrap(err, errExtractCredentials)
		}
		configuration, err := parseCredentials(data)
		if err != nil {
			return ps, err
		}
		if namespaceOwned {
			if err := validateNamespacedConfiguration(configuration); err != nil {
				return ps, err
			}
		}
		ps.Configuration = configuration
		return ps, nil
	}
}

// parseCredentials preserves the Terraform schema's value types. Legacy
// string-encoded booleans remain accepted for existing credential Secrets.
func parseCredentials(data []byte) (map[string]any, error) {
	creds := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &creds); err != nil {
		return nil, errors.New(errUnmarshalCredentials)
	}
	configuration := map[string]any{}
	for _, key := range []string{keyEndpoint, "token", "client_cert_pem", "client_key_pem", "ca_cert_pem", "insecure"} {
		raw, ok := creds[key]
		if !ok || string(raw) == "null" {
			continue
		}
		value, err := parseCredentialValue(key, raw)
		if err != nil {
			return nil, err
		}
		if value != nil {
			configuration[key] = value
		}
	}
	return configuration, nil
}

func parseCredentialValue(key string, raw json.RawMessage) (any, error) {
	if key == "insecure" {
		return parseInsecure(raw)
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, errors.Errorf("invalid credential type for %s", key)
	}
	if value == "" {
		return nil, nil
	}
	return value, nil
}

func parseInsecure(raw json.RawMessage) (any, error) {
	switch string(raw) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	var legacy string
	if err := json.Unmarshal(raw, &legacy); err != nil {
		return nil, errors.New("insecure must be a boolean")
	}
	switch legacy {
	case "":
		return nil, nil
	case "true", "1":
		return true, nil
	case "false", "0":
		return false, nil
	default:
		return nil, errors.New("insecure must be a boolean")
	}
}

func toSharedPCSpec(pc *clusterv1beta1.ProviderConfig) *namespacedv1beta1.ProviderConfigSpec {
	if pc == nil {
		return nil
	}
	return &namespacedv1beta1.ProviderConfigSpec{
		Credentials: namespacedv1beta1.ProviderCredentials(*pc.Spec.Credentials.DeepCopy()),
	}
}

// resolveProviderConfig also reports whether the configuration is a namespaced
// ProviderConfig, which namespace users control.
func resolveProviderConfig(ctx context.Context, crClient client.Client, mg resource.Managed) (*namespacedv1beta1.ProviderConfigSpec, bool, error) {
	switch managed := mg.(type) {
	case resource.LegacyManaged: //nolint:staticcheck // still handling cluster-scoped behavior
		spec, err := resolveLegacy(ctx, crClient, managed)
		return spec, false, err
	case resource.ModernManaged:
		return resolveModern(ctx, crClient, managed)
	default:
		return nil, false, errors.New("resource is not a managed resource")
	}
}

func resolveLegacy(ctx context.Context, crClient client.Client, mg resource.LegacyManaged) (*namespacedv1beta1.ProviderConfigSpec, error) { //nolint:staticcheck // still handling cluster-scoped behavior
	configRef := mg.GetProviderConfigReference()
	if configRef == nil {
		return nil, errors.New(errNoProviderConfig)
	}
	pc := &clusterv1beta1.ProviderConfig{}
	if err := crClient.Get(ctx, types.NamespacedName{Name: configRef.Name}, pc); err != nil {
		return nil, errors.Wrap(err, errGetProviderConfig)
	}

	t := resource.NewLegacyProviderConfigUsageTracker(crClient, &clusterv1beta1.ProviderConfigUsage{})
	if err := t.Track(ctx, mg); err != nil {
		return nil, errors.Wrap(err, errTrackUsage)
	}

	return toSharedPCSpec(pc), nil
}

func resolveModern(ctx context.Context, crClient client.Client, mg resource.ModernManaged) (*namespacedv1beta1.ProviderConfigSpec, bool, error) {
	configRef := mg.GetProviderConfigReference()
	if configRef == nil {
		return nil, false, errors.New(errNoProviderConfig)
	}

	pcRuntimeObj, err := crClient.Scheme().New(namespacedv1beta1.SchemeGroupVersion.WithKind(configRef.Kind))
	if err != nil {
		return nil, false, errors.Wrap(err, "unknown GVK for ProviderConfig")
	}
	pcObj, ok := pcRuntimeObj.(client.Object)
	if !ok {
		// This indicates a programming error, types are not properly generated
		return nil, false, errors.Errorf("%T is not a client.Object", pcRuntimeObj)
	}

	// Namespace will be ignored if the PC is a cluster-scoped type
	if err := crClient.Get(ctx, types.NamespacedName{Name: configRef.Name, Namespace: mg.GetNamespace()}, pcObj); err != nil {
		return nil, false, errors.Wrap(err, errGetProviderConfig)
	}

	var pcSpec namespacedv1beta1.ProviderConfigSpec
	namespaceOwned := false
	pcu := &namespacedv1beta1.ProviderConfigUsage{}
	switch pc := pcObj.(type) {
	case *namespacedv1beta1.ProviderConfig:
		pcSpec = pc.Spec
		if pcSpec.Credentials.SecretRef != nil {
			pcSpec.Credentials.SecretRef.Namespace = mg.GetNamespace()
		}
		namespaceOwned = true
	case *namespacedv1beta1.ClusterProviderConfig:
		if !namespaceAllowed(pc.Spec.AllowedNamespaces, mg.GetNamespace()) {
			return nil, false, errors.Errorf("%s %q", errNamespaceNotAllowed, pc.GetName())
		}
		pcSpec = namespacedv1beta1.ProviderConfigSpec{Credentials: pc.Spec.Credentials}
	default:
		return nil, false, errors.New("unknown provider config type")
	}
	t := resource.NewProviderConfigUsageTracker(crClient, pcu)
	if err := t.Track(ctx, mg); err != nil {
		return nil, false, errors.Wrap(err, errTrackUsage)
	}
	return &pcSpec, namespaceOwned, nil
}

func namespaceAllowed(allowed []string, namespace string) bool {
	if namespace == "" {
		return false
	}
	for _, entry := range allowed {
		if entry == "*" || entry == namespace {
			return true
		}
	}
	return false
}

func validateNamespacedConfiguration(configuration map[string]any) error {
	endpoint, ok := configuration[keyEndpoint].(string)
	if !ok || configuration["token"] == nil {
		return errors.New(errNamespacedCredentials)
	}
	return validateNamespacedEndpoint(endpoint, os.Getenv(envAllowedEndpointHosts))
}

func validateNamespacedEndpoint(raw, allowlist string) error {
	host, err := parseNamespacedHost(raw)
	if err != nil {
		return err
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if isForbiddenIP(addr) {
			return errors.New(errNamespacedEndpoint)
		}
	} else if isForbiddenHostname(host) {
		return errors.New(errNamespacedEndpoint)
	}
	if !matchesHostAllowlist(host, allowlist) {
		return errors.New(errNamespacedEndpoint)
	}
	return nil
}

func parseNamespacedHost(raw string) (string, error) {
	if strings.IndexFunc(raw, isInvalidURLRune) >= 0 || strings.Contains(raw, "#") {
		return "", errors.New(errNamespacedEndpoint)
	}
	parsed, err := url.Parse(raw)
	if err != nil || !isPermittedNamespacedURL(parsed) {
		return "", errors.New(errNamespacedEndpoint)
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if host == "" {
		return "", errors.New(errNamespacedEndpoint)
	}
	return host, nil
}

func isPermittedNamespacedURL(parsed *url.URL) bool {
	if parsed.Scheme != "https" || parsed.User != nil {
		return false
	}
	if parsed.RawQuery != "" || parsed.ForceQuery {
		return false
	}
	return parsed.Path == "" || parsed.Path == "/"
}

func isInvalidURLRune(r rune) bool {
	return unicode.IsControl(r) || unicode.IsSpace(r)
}

func isForbiddenIP(addr netip.Addr) bool {
	if addr.Zone() != "" {
		return true
	}
	addr = addr.Unmap()
	if isNonPublicIP(addr) {
		return true
	}
	for _, prefix := range restrictedPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func isNonPublicIP(addr netip.Addr) bool {
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() {
		return true
	}
	return addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified()
}

func isForbiddenHostname(host string) bool {
	if host == "localhost" || host == "metadata.google.internal" || host == "metadata.goog" {
		return true
	}
	for _, suffix := range []string{".localhost", ".local", ".cluster.local", ".svc"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return !hasAlphabeticTLD(host)
}

func hasAlphabeticTLD(host string) bool {
	dot := strings.LastIndexByte(host, '.')
	if dot <= 0 || dot == len(host)-1 {
		return false
	}
	tld := host[dot+1:]
	if len(tld) < 2 {
		return false
	}
	for i := 0; i < len(tld); i++ {
		if tld[i] < 'a' || tld[i] > 'z' {
			return false
		}
	}
	return true
}

func matchesHostAllowlist(host, allowlist string) bool {
	if strings.TrimSpace(allowlist) == "" {
		return true
	}
	for _, rawEntry := range strings.Split(allowlist, ",") {
		entry := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rawEntry), "."))
		if entry == "" {
			continue
		}
		if strings.HasPrefix(entry, ".") {
			if strings.HasSuffix(host, entry) && len(host) > len(entry) {
				return true
			}
			continue
		}
		if host == entry {
			return true
		}
	}
	return false
}

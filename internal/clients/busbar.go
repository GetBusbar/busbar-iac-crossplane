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
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	clusterv1beta1 "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/v1beta1"
	namespacedv1beta1 "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/v1beta1"
)

// EscapeTerraformTemplate encodes a literal string for Terraform JSON.
func EscapeTerraformTemplate(s string) string {
	return strings.NewReplacer("${", "$${", "%{", "%%{").Replace(s)
}

// NamespaceOwned indicates that the subprocess must use tenant egress policy.
const NamespaceOwned = "namespace-owned"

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
	errNamespacedSecretRef   = "a namespaced ProviderConfig can only read a Secret in its own namespace"

	// AllowedEndpointHostsEnv optionally restricts namespaced ProviderConfig
	// endpoints to a comma-separated list of exact hostnames or ".domain" suffixes.
	AllowedEndpointHostsEnv = "BUSBAR_ALLOWED_ENDPOINT_HOSTS"
	envAllowedEndpointHosts = AllowedEndpointHostsEnv
)

var restrictedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2001:2::/48"),
	netip.MustParsePrefix("2001:10::/28"),
	netip.MustParsePrefix("2001:20::/28"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
	netip.MustParsePrefix("5f00::/16"),
	netip.MustParsePrefix("fec0::/10"),
}

// keyEndpoint and keyToken are credentials keys for the Busbar API endpoint and token.
const (
	keyEndpoint = "endpoint"
	keyToken    = "token"
)

// TerraformSetupBuilder returns a function that builds Terraform provider setup configuration.
func TerraformSetupBuilder(version, providerSource, providerVersion string, reader client.Reader, proxy string, managementPoliciesEnabled bool) terraform.SetupFn {
	return func(ctx context.Context, crClient client.Client, mg resource.Managed) (terraform.Setup, error) {
		ps := terraform.Setup{
			Version: version,
			Requirement: terraform.ProviderRequirement{
				Source:  providerSource,
				Version: providerVersion,
			},
		}

		pcSpec, namespaceOwned, err := resolveProviderConfig(ctx, crClient, reader, mg, managementPoliciesEnabled)
		if err != nil {
			return terraform.Setup{}, errors.Wrap(err, "cannot resolve provider config")
		}

		configuration, err := providerCredentials(ctx, crClient, pcSpec, namespaceOwned)
		if err != nil {
			return ps, err
		}
		if namespaceOwned {
			if proxy == "" {
				return ps, errors.New("namespaced Terraform egress proxy is required")
			}
			if err := validateNamespacedConfiguration(configuration); err != nil {
				return ps, err
			}
			ps.ClientMetadata = map[string]string{NamespaceOwned: proxy}
		}
		ps.Configuration = configuration
		return ps, nil
	}
}

func providerCredentials(ctx context.Context, crClient client.Client, credentials *namespacedv1beta1.ProviderCredentials, namespaceOwned bool) (terraform.ProviderConfiguration, error) {
	if namespaceOwned && credentials.Source != xpv1.CredentialsSourceSecret {
		return nil, errors.Errorf("credential source %s requires a cluster-scoped provider configuration", credentials.Source)
	}
	if credentials.Source == xpv1.CredentialsSourceNone {
		return terraform.ProviderConfiguration{}, nil
	}
	data, err := extractCredentials(ctx, crClient, credentials.Source, credentials.CommonCredentialSelectors)
	if err != nil {
		return nil, errors.Wrap(err, errExtractCredentials)
	}
	return parseCredentials(data)
}

// parseCredentials preserves the Terraform schema's value types. Legacy
// string-encoded booleans remain accepted for existing credential Secrets.
func parseCredentials(data []byte) (map[string]any, error) {
	creds := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &creds); err != nil {
		return nil, errors.New(errUnmarshalCredentials)
	}
	configuration := map[string]any{}
	for _, key := range []string{keyEndpoint, keyToken, "client_cert_pem", "client_key_pem", "ca_cert_pem", "insecure"} {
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

func toSharedPCSpec(pc *clusterv1beta1.ProviderConfig) *namespacedv1beta1.ProviderCredentials {
	if pc == nil {
		return nil
	}
	credentials := namespacedv1beta1.ProviderCredentials(*pc.Spec.Credentials.DeepCopy())
	return &credentials
}

// resolveProviderConfig also reports whether the configuration is a namespaced
// ProviderConfig, which namespace users control.
func resolveProviderConfig(ctx context.Context, crClient client.Client, reader client.Reader, mg resource.Managed, managementPoliciesEnabled bool) (*namespacedv1beta1.ProviderCredentials, bool, error) {
	switch managed := mg.(type) {
	case resource.LegacyManaged: //nolint:staticcheck // still handling cluster-scoped behavior
		spec, err := resolveLegacy(ctx, crClient, reader, managed, managementPoliciesEnabled)
		return spec, false, err
	case resource.ModernManaged:
		return resolveModern(ctx, crClient, reader, managed, managementPoliciesEnabled)
	default:
		return nil, false, errors.New("resource is not a managed resource")
	}
}

func resolveLegacy(ctx context.Context, crClient client.Client, reader client.Reader, mg resource.LegacyManaged, managementPoliciesEnabled bool) (*namespacedv1beta1.ProviderCredentials, error) { //nolint:staticcheck // still handling cluster-scoped behavior
	configRef := mg.GetProviderConfigReference()
	if configRef == nil {
		return nil, errors.New(errNoProviderConfig)
	}
	pc := &clusterv1beta1.ProviderConfig{}
	key := client.ObjectKey{Name: configRef.Name}
	if err := currentLegacyConfig(ctx, reader, key, pc, mg, managementPoliciesEnabled); err != nil {
		return nil, errors.Join(err, clearStaleLegacyUsage(ctx, crClient, reader, mg))
	}
	if meta.WasDeleted(pc) {
		usage := &clusterv1beta1.ProviderConfigUsage{}
		if err := requireExistingUsage(ctx, reader, pc, mg, usage, clusterv1beta1.ProviderConfigKind); err != nil {
			return nil, errors.Join(err, clearStaleLegacyUsage(ctx, crClient, reader, mg))
		}
		return toSharedPCSpec(pc), nil
	}
	uid := pc.GetUID()
	check := checkUsageTarget(reader, key, pc)
	usageClient := &labelSafeUsageClient{
		Client: crClient, owner: mg.GetUID(), configUID: uid,
		configKind: clusterv1beta1.ProviderConfigKind, configName: configRef.Name, checkConfig: check,
	}
	t := resource.NewLegacyProviderConfigUsageTracker(usageClient, &clusterv1beta1.ProviderConfigUsage{})
	if err := t.Track(ctx, mg); err != nil {
		return nil, errors.Wrap(err, errTrackUsage)
	}
	err := currentLegacyConfig(ctx, reader, key, pc, mg, managementPoliciesEnabled)
	if err := usageClient.checkRegistration(ctx, pc, err); err != nil {
		return nil, err
	}
	return toSharedPCSpec(pc), nil
}

func checkUsageTarget(reader client.Reader, key client.ObjectKey, pc client.Object) func(context.Context) error {
	uid := pc.GetUID()
	return func(ctx context.Context) error {
		current := pc.DeepCopyObject().(client.Object)
		if err := reader.Get(ctx, key, current); err != nil {
			return errors.Wrap(err, errGetProviderConfig)
		}
		if current.GetUID() != uid {
			return errors.New("referenced ProviderConfig was replaced while recording usage")
		}
		if meta.WasDeleted(current) {
			return errors.New("referenced ProviderConfig is terminating")
		}
		return nil
	}
}

func currentLegacyConfig(ctx context.Context, reader client.Reader, key client.ObjectKey, pc *clusterv1beta1.ProviderConfig, mg resource.LegacyManaged, managementPoliciesEnabled bool) error { //nolint:staticcheck // still handling cluster-scoped behavior
	if err := reader.Get(ctx, key, pc); err != nil {
		return errors.Wrap(err, errGetProviderConfig)
	}
	if meta.WasDeleted(pc) && !deletingExternalResource(mg, managementPoliciesEnabled) {
		return errors.New("referenced ProviderConfig is terminating")
	}
	return nil
}

func clearStaleLegacyUsage(ctx context.Context, c client.Client, reader client.Reader, mg resource.LegacyManaged) error { //nolint:staticcheck // still handling cluster-scoped behavior
	if mg.GetUID() == "" {
		return nil
	}
	usage := &clusterv1beta1.ProviderConfigUsage{}
	key := client.ObjectKey{Name: string(mg.GetUID())}
	if err := reader.Get(ctx, key, usage); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(usage, mg) || usage.GetProviderConfigReference().Name == mg.GetProviderConfigReference().Name {
		return nil
	}
	uid, version := usage.GetUID(), usage.GetResourceVersion()
	return client.IgnoreNotFound(c.Delete(ctx, usage, client.Preconditions{UID: &uid, ResourceVersion: &version}))
}

func resolveModern(ctx context.Context, crClient client.Client, reader client.Reader, mg resource.ModernManaged, managementPoliciesEnabled bool) (*namespacedv1beta1.ProviderCredentials, bool, error) {
	configRef := mg.GetProviderConfigReference()
	if configRef == nil {
		return nil, false, errors.New(errNoProviderConfig)
	}

	pc, key, err := modernConfigObject(configRef, mg.GetNamespace())
	if err != nil {
		return nil, false, errors.Join(err, clearStaleUsage(ctx, crClient, reader, mg))
	}
	if err := currentConfig(ctx, reader, key, pc, mg, managementPoliciesEnabled); err != nil {
		return nil, false, errors.Join(err, clearStaleUsage(ctx, crClient, reader, mg))
	}
	if meta.WasDeleted(pc) {
		usage := &namespacedv1beta1.ProviderConfigUsage{}
		if err := requireExistingUsage(ctx, reader, pc, mg, usage, configRef.Kind); err != nil {
			return nil, false, errors.Join(err, clearStaleUsage(ctx, crClient, reader, mg))
		}
		return modernCredentials(pc, mg.GetNamespace())
	}
	uid := pc.GetUID()
	check := checkUsageTarget(reader, key, pc)
	usageClient := &labelSafeUsageClient{
		Client: crClient, owner: mg.GetUID(), configUID: uid,
		configKind: configRef.Kind, configName: configRef.Name, checkConfig: check,
	}
	t := resource.NewProviderConfigUsageTracker(usageClient, &namespacedv1beta1.ProviderConfigUsage{})
	if err := t.Track(ctx, mg); err != nil {
		return nil, false, errors.Wrap(err, errTrackUsage)
	}
	err = currentConfig(ctx, reader, key, pc, mg, managementPoliciesEnabled)
	if err := usageClient.checkRegistration(ctx, pc, err); err != nil {
		return nil, false, err
	}
	return modernCredentials(pc, mg.GetNamespace())
}

func modernConfigObject(ref *xpv1.ProviderConfigReference, namespace string) (client.Object, client.ObjectKey, error) {
	key := client.ObjectKey{Name: ref.Name}
	switch ref.Kind {
	case "ProviderConfig":
		key.Namespace = namespace
		return &namespacedv1beta1.ProviderConfig{}, key, nil
	case "ClusterProviderConfig":
		return &namespacedv1beta1.ClusterProviderConfig{}, key, nil
	case "ProviderConfigUsage":
		return nil, key, errors.New("unknown provider config type")
	default:
		return nil, key, errors.New("unknown GVK for ProviderConfig")
	}
}

func currentConfig(ctx context.Context, reader client.Reader, key client.ObjectKey, pc client.Object, mg resource.ModernManaged, managementPoliciesEnabled bool) error {
	if err := reader.Get(ctx, key, pc); err != nil {
		return errors.Wrap(err, errGetProviderConfig)
	}
	if shared, ok := pc.(*namespacedv1beta1.ClusterProviderConfig); ok {
		if !namespaceAllowed(shared.Spec.AllowedNamespaces, mg.GetNamespace()) && !deletionGranted(shared.Spec.DeletionGrants, mg, managementPoliciesEnabled) {
			return errors.Errorf("%s %q", errNamespaceNotAllowed, pc.GetName())
		}
	}
	if meta.WasDeleted(pc) && !deletingExternalResource(mg, managementPoliciesEnabled) {
		return errors.New("referenced ProviderConfig is terminating")
	}
	return nil
}

func modernCredentials(pc client.Object, namespace string) (*namespacedv1beta1.ProviderCredentials, bool, error) {
	switch pc := pc.(type) {
	case *namespacedv1beta1.ProviderConfig:
		credentials := namespacedv1beta1.ProviderCredentials(*pc.Spec.Credentials.DeepCopy())
		if credentials.SecretRef != nil {
			// A namespaced ProviderConfig may only read Secrets in its own
			// namespace. Reject another namespace instead of silently ignoring it.
			if ref := credentials.SecretRef.Namespace; ref != "" && ref != namespace {
				return nil, false, errors.Errorf("%s: spec.credentials.secretRef.namespace %q must be empty or match the ProviderConfig namespace %q", errNamespacedSecretRef, ref, namespace)
			}
			credentials.SecretRef.Namespace = namespace
		}
		return &credentials, true, nil
	case *namespacedv1beta1.ClusterProviderConfig:
		return pc.Spec.Credentials.DeepCopy(), false, nil
	default:
		return nil, false, errors.New("unknown provider config type")
	}
}

func clearStaleUsage(ctx context.Context, c client.Client, reader client.Reader, mg resource.ModernManaged) error {
	if mg.GetUID() == "" {
		return nil
	}
	usage := &namespacedv1beta1.ProviderConfigUsage{}
	key := client.ObjectKey{Namespace: mg.GetNamespace(), Name: string(mg.GetUID())}
	if err := reader.Get(ctx, key, usage); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(usage, mg) || usage.GetProviderConfigReference() == *mg.GetProviderConfigReference() {
		return nil
	}
	uid, version := usage.GetUID(), usage.GetResourceVersion()
	return client.IgnoreNotFound(c.Delete(ctx, usage, client.Preconditions{UID: &uid, ResourceVersion: &version}))
}

func hasCreateMarker(mg resource.Managed) bool {
	ann := mg.GetAnnotations()
	return ann[meta.AnnotationKeyExternalCreatePending] != "" || ann[meta.AnnotationKeyExternalCreateSucceeded] != ""
}

func deletingExternalResource(mg resource.Managed, managementPoliciesEnabled bool) bool {
	if !meta.WasDeleted(mg) || (meta.GetExternalName(mg) == "" && !hasCreateMarker(mg)) {
		return false
	}
	if policies := mg.GetManagementPolicies(); explicitManagementPolicies(policies, managementPoliciesEnabled) {
		return policiesAllowDelete(policies)
	}
	legacy, ok := mg.(resource.Orphanable)
	return !ok || legacy.GetDeletionPolicy() != xpv1.DeletionOrphan
}

// Match Crossplane Runtime precedence: explicit management policies other
// than the default ["*"] supersede legacy deletionPolicy: Orphan.
func explicitManagementPolicies(policies xpv1.ManagementPolicies, enabled bool) bool {
	if !enabled || len(policies) == 0 {
		return false
	}
	return len(policies) != 1 || policies[0] != xpv1.ManagementActionAll
}

func policiesAllowDelete(policies xpv1.ManagementPolicies) bool {
	for _, action := range policies {
		if action == xpv1.ManagementActionDelete || action == xpv1.ManagementActionAll {
			return true
		}
	}
	return false
}

func deletionGranted(grants []namespacedv1beta1.DeletionGrant, mg resource.ModernManaged, managementPoliciesEnabled bool) bool {
	if !deletingExternalResource(mg, managementPoliciesEnabled) || mg.GetUID() == "" {
		return false
	}
	for _, grant := range grants {
		if grant.ResourceUID == string(mg.GetUID()) && grant.ExternalName == meta.GetExternalName(mg) {
			return true
		}
	}
	return false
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
	return validateNamespacedHost(host, allowlist)
}

func validateNamespacedHost(host, allowlist string) error {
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
	if _, err := netip.ParseAddr(host); err != nil && !isValidHostname(host) {
		return "", errors.New(errNamespacedEndpoint)
	}
	return host, nil
}

func isValidHostname(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !isValidHostnameLabel(label) {
			return false
		}
	}
	return true
}

func isValidHostnameLabel(label string) bool {
	if len(label) == 0 || len(label) > 63 {
		return false
	}
	if label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for i := 0; i < len(label); i++ {
		if !isHostnameChar(label[i]) {
			return false
		}
	}
	return true
}

func isHostnameChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-'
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
	if strings.HasPrefix(tld, "xn--") {
		return isValidPunycodeTLD(tld)
	}
	for i := 0; i < len(tld); i++ {
		if tld[i] < 'a' || tld[i] > 'z' {
			return false
		}
	}
	return true
}

func isValidPunycodeTLD(tld string) bool {
	if len(tld) < 5 || tld[len(tld)-1] == '-' {
		return false
	}
	for i := 4; i < len(tld); i++ {
		c := tld[i]
		isAlpha := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '-' {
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

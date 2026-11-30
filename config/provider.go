package config

import (
	// Note: we import this to embed the provider schema document produced by
	// `terraform providers schema -json` for registry.terraform.io/getbusbar/busbar.
	_ "embed"

	ujconfig "github.com/crossplane/upjet/v2/pkg/config"

	"github.com/GetBusbar/busbar-iac-crossplane/config/internal/busbar"
)

const (
	resourcePrefix = "busbar"
	modulePath     = "github.com/GetBusbar/busbar-iac-crossplane"
)

//go:embed schema.json
var providerSchema []byte

//go:embed provider-metadata.yaml
var providerMetadata []byte

// cliResources lists the framework-backed Terraform resources generated from
// the published schema and reconciled with the Terraform CLI runtime.
var cliResources = []string{
	busbar.VirtualKeyResource + "$",
	busbar.HookResource + "$",
	busbar.ConfigResource + "$",
}

// GetProvider returns the cluster-scoped provider configuration.
func GetProvider() *ujconfig.Provider {
	return newProvider("busbar.crossplane.io")
}

// GetProviderNamespaced returns the namespaced provider configuration.
func GetProviderNamespaced() *ujconfig.Provider {
	return newProvider("busbar.m.crossplane.io", ujconfig.WithExampleManifestConfiguration(ujconfig.ExampleManifestConfiguration{
		ManagedResourceNamespace: "crossplane-system",
	}))
}

func newProvider(rootGroup string, scopeOptions ...ujconfig.ProviderOption) *ujconfig.Provider {
	options := make([]ujconfig.ProviderOption, 0, 4+len(scopeOptions))
	options = append(options,
		ujconfig.WithRootGroup(rootGroup),
		ujconfig.WithIncludeList(cliResources),
		ujconfig.WithFeaturesPackage("internal/features"),
		ujconfig.WithDefaultResourceOptions(ExternalNameConfigurations()),
	)
	options = append(options, scopeOptions...)
	pc := ujconfig.NewProvider(providerSchema, resourcePrefix, modulePath, providerMetadata, options...)
	busbar.Configure(pc)
	pc.ConfigureResources()
	return pc
}

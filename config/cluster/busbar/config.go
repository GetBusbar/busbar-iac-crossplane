// Package busbar contains the cluster-scoped resource configurations for the
// busbar Terraform provider (busbar_virtual_key, busbar_hook, busbar_config).
package busbar

import (
	ujconfig "github.com/crossplane/upjet/v2/pkg/config"

	shared "github.com/GetBusbar/provider-busbar/config/internal/busbar"
)

// Group is the API group for all busbar managed resources.
const Group = shared.Group

// Configure registers the per-resource overrides (kinds, groups) for the
// cluster-scoped provider.
func Configure(p *ujconfig.Provider) {
	shared.Configure(p)
}

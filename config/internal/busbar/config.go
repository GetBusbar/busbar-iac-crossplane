// Package busbar contains the shared resource configurations for the
// busbar Terraform provider (busbar_virtual_key, busbar_hook, busbar_config).
package busbar

import (
	ujconfig "github.com/crossplane/upjet/v2/pkg/config"
)

// Group is the API group for all busbar managed resources.
const Group = "busbar"

const (
	// VirtualKeyResource is the Terraform resource for a Busbar virtual key.
	VirtualKeyResource = "busbar_virtual_key"
	// HookResource is the Terraform resource for a Busbar hook.
	HookResource = "busbar_hook"
	// ConfigResource is the Terraform resource for Busbar configuration.
	ConfigResource = "busbar_config"
)

// Configure registers the per-resource overrides (kinds, groups) for both API scopes.
func Configure(p *ujconfig.Provider) {
	p.AddResourceConfigurator(VirtualKeyResource, func(r *ujconfig.Resource) {
		r.ShortGroup = Group
		r.Kind = "VirtualKey"
		r.UseAsync = false
	})
	p.AddResourceConfigurator(HookResource, func(r *ujconfig.Resource) {
		r.ShortGroup = Group
		r.Kind = "Hook"
		r.UseAsync = false
	})
	p.AddResourceConfigurator(ConfigResource, func(r *ujconfig.Resource) {
		r.ShortGroup = Group
		r.Kind = "Config"
		r.UseAsync = false
	})
}

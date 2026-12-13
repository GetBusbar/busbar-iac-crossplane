package config

import (
	"errors"

	"github.com/crossplane/upjet/v2/pkg/config"

	"github.com/GetBusbar/busbar-iac-crossplane/config/internal/busbar"
)

// ExternalNameConfigs contains all external name configurations for this
// provider.
//
// busbar identity model:
//   - busbar_virtual_key: the server assigns an opaque id (vk_...) at create.
//     The plaintext secret is only returned once, so the id is the stable
//     external name -> IdentifierFromProvider.
//   - busbar_config: a per-gateway singleton whose "id" is set by the
//     provider (always "config") -> IdentifierFromProvider.
//   - busbar_hook: identified by its "name" (there is no separate id
//     attribute; ImportState passes through name) -> NameAsIdentifier.
var ExternalNameConfigs = map[string]config.ExternalName{
	busbar.VirtualKeyResource: config.IdentifierFromProvider,
	busbar.ConfigResource: config.NewExternalNameFrom(config.IdentifierFromProvider,
		config.WithGetExternalNameFn(func(_ config.GetExternalNameFn, state map[string]any) (string, error) {
			if state["id"] != "config" {
				return "", errors.New("Terraform state is missing the Config singleton ID")
			}
			return "config", nil
		})),
	busbar.HookResource: config.NewExternalNameFrom(config.NameAsIdentifier,
		config.WithGetExternalNameFn(func(_ config.GetExternalNameFn, state map[string]any) (string, error) {
			name, ok := state["name"].(string)
			if !ok || name == "" {
				return "", errors.New("hook name is missing from Terraform state")
			}
			return name, nil
		})),
}

// ExternalNameConfigurations applies all external name configs listed in the
// table ExternalNameConfigs.
func ExternalNameConfigurations() config.ResourceOption {
	return func(r *config.Resource) {
		if e, ok := ExternalNameConfigs[r.Name]; ok {
			r.ExternalName = e
		}
	}
}

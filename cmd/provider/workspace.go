package main

import (
	"github.com/crossplane/crossplane-runtime/v2/pkg/feature"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"

	"github.com/GetBusbar/busbar-iac-crossplane/internal/controller"
)

// newWorkspaceStore shares controller flags so initProvider and ignore_changes follow the
// management-policy flag enabled during controller setup.
func newWorkspaceStore(log logging.Logger, flags *feature.Flags) *controller.WorkspaceStore {
	return controller.NewWorkspaceStore(log, flags)
}

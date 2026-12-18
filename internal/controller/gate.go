package controller

import (
	"context"
	"fmt"

	xpcontroller "github.com/crossplane/crossplane-runtime/v2/pkg/controller"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

// RegisterGatedSetup registers a deferred controller setup callback on gate,
// logging any setup failure through both the provider logger and manager logger
// and propagating the failure through a manager runnable.
func RegisterGatedSetup(
	mgr ctrl.Manager,
	log logging.Logger,
	gate xpcontroller.Gate,
	setup func() error,
	msg string,
	dependencies ...schema.GroupVersionKind,
) error {
	if len(dependencies) == 0 {
		return fmt.Errorf("%s: at least one GVK dependency is required", msg)
	}
	gvk := dependencies[0].String()
	errCh := make(chan error, 1)
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		select {
		case err := <-errCh:
			return err
		case <-ctx.Done():
			return nil
		}
	})); err != nil {
		return err
	}
	gate.Register(func() {
		if err := setup(); err != nil {
			if log != nil {
				log.Info(msg, "gvk", gvk, "error", err)
			}
			mgr.GetLogger().Error(err, msg, "gvk", gvk)
			select {
			case errCh <- fmt.Errorf("%s (%s): %w", msg, gvk, err):
			default:
			}
		}
	}, dependencies...)
	return nil
}

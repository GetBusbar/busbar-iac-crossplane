package providerconfig

import (
	"context"

	"github.com/crossplane/crossplane-runtime/v2/pkg/event"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/providerconfig"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/controller"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/v1beta1"
	busbarcontroller "github.com/GetBusbar/busbar-iac-crossplane/internal/controller"
)

// Setup adds a controller that reconciles ProviderConfigs and ClusterProviderConfigs
// by accounting for their current usage.
func Setup(mgr ctrl.Manager, o controller.Options) error {
	if err := setupCluster(mgr, o); err != nil {
		return err
	}
	return setupNamespaced(mgr, o)
}

// setupCluster adds a controller that reconciles ClusterProviderConfigs by accounting for
// their current usage.
func setupCluster(mgr ctrl.Manager, o controller.Options) error {
	name := providerconfig.ControllerName(v1beta1.ClusterProviderConfigGroupKind)

	of := resource.ProviderConfigKinds{
		Config:    v1beta1.ClusterProviderConfigGroupVersionKind,
		Usage:     v1beta1.ProviderConfigUsageGroupVersionKind,
		UsageList: v1beta1.ProviderConfigUsageListGroupVersionKind,
	}

	return ctrl.NewControllerManagedBy(mgr).
		Named(name).
		WithOptions(o.ForControllerRuntime()).
		For(&v1beta1.ClusterProviderConfig{}).
		Watches(&v1beta1.ProviderConfigUsage{}, usageWatch(v1beta1.ClusterProviderConfigKind, false)).
		Complete(busbarcontroller.ScopeUsage(providerconfig.NewReconciler(busbarcontroller.UsageManager(mgr, false), of,
			providerconfig.WithLogger(o.Logger.WithValues("controller", name)),
			providerconfig.WithRecorder(event.NewAPIRecorder(mgr.GetEventRecorderFor(name)))))) //nolint:staticcheck // suppress until crossplane-runtime offers the new recorder api
}

// setupNamespaced adds a controller that reconciles ProviderConfigs by accounting for
// their current usage.
func setupNamespaced(mgr ctrl.Manager, o controller.Options) error {
	name := providerconfig.ControllerName(v1beta1.ProviderConfigGroupKind)

	of := resource.ProviderConfigKinds{
		Config:    v1beta1.ProviderConfigGroupVersionKind,
		Usage:     v1beta1.ProviderConfigUsageGroupVersionKind,
		UsageList: v1beta1.ProviderConfigUsageListGroupVersionKind,
	}

	return ctrl.NewControllerManagedBy(mgr).
		Named(name).
		WithOptions(o.ForControllerRuntime()).
		For(&v1beta1.ProviderConfig{}).
		Watches(&v1beta1.ProviderConfigUsage{}, usageWatch(v1beta1.ProviderConfigKind, true)).
		Complete(busbarcontroller.ScopeUsage(providerconfig.NewReconciler(busbarcontroller.UsageManager(mgr, true), of,
			providerconfig.WithLogger(o.Logger.WithValues("controller", name)),
			providerconfig.WithRecorder(event.NewAPIRecorder(mgr.GetEventRecorderFor(name)))))) //nolint:staticcheck // suppress until crossplane-runtime offers the new recorder api
}

func usageWatch(kind string, scoped bool) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		usage, ok := obj.(*v1beta1.ProviderConfigUsage)
		if !ok {
			return nil
		}
		ref := usage.GetProviderConfigReference()
		if ref.Kind != kind {
			return nil
		}
		key := client.ObjectKey{Name: ref.Name}
		if scoped {
			key.Namespace = usage.GetNamespace()
		}
		return []reconcile.Request{{NamespacedName: key}}
	})
}

// SetupGated adds a controller that reconciles ProviderConfigs and ClusterProviderConfigs
// by accounting for their current usage.
func SetupGated(mgr ctrl.Manager, o controller.Options) error {
	o.Gate.Register(func() {
		if err := setupCluster(mgr, o); err != nil {
			mgr.GetLogger().Error(err, "unable to setup reconciler", "gvk", v1beta1.ClusterProviderConfigGroupVersionKind.String())
		}
	}, v1beta1.ClusterProviderConfigGroupVersionKind, v1beta1.ProviderConfigUsageGroupVersionKind)
	o.Gate.Register(func() {
		if err := setupNamespaced(mgr, o); err != nil {
			mgr.GetLogger().Error(err, "unable to setup reconciler", "gvk", v1beta1.ProviderConfigGroupVersionKind.String())
		}
	}, v1beta1.ProviderConfigGroupVersionKind, v1beta1.ProviderConfigUsageGroupVersionKind)
	return nil
}

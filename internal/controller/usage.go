package controller

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type usageNamespaceKey struct{}

type usageManager struct {
	manager.Manager
	scoped bool
}

// UsageManager adapts provider-config accounting to current API-server reads.
func UsageManager(mgr manager.Manager, scoped bool) manager.Manager {
	return usageManager{Manager: mgr, scoped: scoped}
}

func (m usageManager) GetClient() client.Client {
	return usageClient{Client: m.Manager.GetClient(), reader: m.GetAPIReader(), scoped: m.scoped}
}

type usageClient struct {
	client.Client
	reader client.Reader
	scoped bool
}

func (c usageClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, options ...client.GetOption) error {
	return c.reader.Get(ctx, key, obj, options...)
}

func (c usageClient) List(ctx context.Context, list client.ObjectList, options ...client.ListOption) error {
	if c.scoped {
		namespace, _ := ctx.Value(usageNamespaceKey{}).(string)
		options = append(options, client.InNamespace(namespace))
	}
	return c.reader.List(ctx, list, options...)
}

// ScopeUsage passes the reconciled config namespace to its usage-list client.
func ScopeUsage(inner reconcile.Reconciler) reconcile.Reconciler {
	return reconcile.Func(func(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
		return inner.Reconcile(context.WithValue(ctx, usageNamespaceKey{}, req.Namespace), req)
	})
}

package controller

import (
	"context"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cluster "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/v1beta1"
	namespaced "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/v1beta1"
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
	opts := (&client.ListOptions{}).ApplyOptions(options)
	switch list.(type) {
	case *cluster.ProviderConfigUsageList, *namespaced.ProviderConfigUsageList:
		if opts.LabelSelector != nil {
			if name, ok := opts.LabelSelector.RequiresExactMatch(xpv1.LabelKeyProviderName); ok {
				return c.listUsages(ctx, list, opts, name)
			}
		}
	}
	return c.reader.List(ctx, list, options...)
}

func (c usageClient) listUsages(ctx context.Context, list client.ObjectList, opts *client.ListOptions, name string) error { //nolint:gocyclo // legacy and modern references have different fields
	kind, _ := opts.LabelSelector.RequiresExactMatch(xpv1.LabelKeyProviderKind)
	requirements, selectable := opts.LabelSelector.Requirements()
	if !selectable {
		return c.reader.List(ctx, list, opts)
	}
	// Crossplane passes the full identity as labels. Read the usage references
	// directly to handle both ordinary and hashed labels and records restored
	// without labels.
	selector := labels.NewSelector()
	for i := range requirements {
		switch requirements[i].Key() {
		case xpv1.LabelKeyProviderName, xpv1.LabelKeyProviderKind:
		default:
			selector = selector.Add(requirements[i])
		}
	}
	opts.LabelSelector = selector
	if err := c.reader.List(ctx, list, opts); err != nil {
		return err
	}
	switch usages := list.(type) {
	case *cluster.ProviderConfigUsageList:
		items := usages.Items[:0]
		for i := range usages.Items {
			if usages.Items[i].GetProviderConfigReference().Name == name {
				items = append(items, usages.Items[i])
			}
		}
		usages.Items = items
	case *namespaced.ProviderConfigUsageList:
		if kind == "" {
			if c.scoped {
				kind = namespaced.ProviderConfigKind
			} else {
				kind = namespaced.ClusterProviderConfigKind
			}
		}
		items := usages.Items[:0]
		for i := range usages.Items {
			ref := usages.Items[i].GetProviderConfigReference()
			if ref.Name == name && ref.Kind == kind {
				items = append(items, usages.Items[i])
			}
		}
		usages.Items = items
	}
	return nil
}

// ScopeUsage passes the reconciled config namespace to its usage-list client.
func ScopeUsage(inner reconcile.Reconciler) reconcile.Reconciler {
	return reconcile.Func(func(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
		return inner.Reconcile(context.WithValue(ctx, usageNamespaceKey{}, req.Namespace), req)
	})
}

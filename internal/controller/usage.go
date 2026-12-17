package controller

import (
	"context"
	"errors"
	"sync/atomic"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cluster "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/v1beta1"
	namespaced "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/v1beta1"
	"github.com/GetBusbar/busbar-iac-crossplane/internal/clients"
)

type usageNamespaceKey struct{}
type usageDeletingKey struct{}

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
	err := c.reader.Get(ctx, key, obj, options...)
	if err == nil {
		if deleting, ok := ctx.Value(usageDeletingKey{}).(*atomic.Bool); ok {
			deleting.Store(!obj.GetDeletionTimestamp().IsZero())
		}
	}
	return err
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
		return errors.New("ProviderConfigUsage list requires an exact ProviderConfig name")
	}
	return c.reader.List(ctx, list, options...)
}

func (c usageClient) listUsages(ctx context.Context, list client.ObjectList, opts *client.ListOptions, name string) error {
	kind := c.resolveUsageKind(list, opts.LabelSelector)
	requirements, selectable := opts.LabelSelector.Requirements()
	if !selectable {
		return nil
	}
	selector := supplementaryUsageSelector(requirements)

	seen := make(map[types.UID]bool)
	var matches []runtime.Object
	noHashReq, err := labels.NewRequirement(clients.ProviderConfigHashLabel, selection.DoesNotExist, nil)
	if err != nil {
		return err
	}
	deleting, err := c.isDeletingConfig(ctx, list, kind, opts.Namespace, name)
	if err != nil {
		return err
	}
	listReader := client.Reader(c.Client)
	if deleting {
		listReader = c.reader
	}
	// Query unmigrated legacy usages (without the hash label) before the hash
	// query so migrated usages carrying both labels are not fetched twice and a
	// concurrent backfill during the two LISTs cannot slip between them.
	legacyReq, _ := labels.Set{xpv1.LabelKeyProviderName: clients.LegacyProviderNameLabel(name)}.AsSelector().Requirements()
	hashReq, _ := labels.Set{clients.ProviderConfigHashLabel: clients.ProviderConfigHash(kind, name)}.AsSelector().Requirements()
	for _, query := range []labels.Selector{
		selector.Add(legacyReq...).Add(*noHashReq),
		selector.Add(hashReq...),
	} {
		opts.LabelSelector = query
		if err := listReader.List(ctx, list, opts); err != nil {
			return err
		}
		items, err := meta.ExtractListWithAlloc(list)
		if err != nil {
			return err
		}
		matches = appendMatchingUsages(matches, seen, items, name, kind)
	}
	return meta.SetList(list, matches)
}

func (c usageClient) resolveUsageKind(list client.ObjectList, selector labels.Selector) string {
	if kind, exact := selector.RequiresExactMatch(xpv1.LabelKeyProviderKind); exact && kind != "" {
		return kind
	}
	if _, modern := list.(*namespaced.ProviderConfigUsageList); modern && !c.scoped {
		return namespaced.ClusterProviderConfigKind
	}
	return cluster.ProviderConfigKind
}

func appendMatchingUsages(matches []runtime.Object, seen map[types.UID]bool, items []runtime.Object, name, kind string) []runtime.Object {
	for _, item := range items {
		if obj, ok := item.(client.Object); ok && matchesUsage(obj, name, kind) && !seen[obj.GetUID()] {
			matches = append(matches, item)
			seen[obj.GetUID()] = true
		}
	}
	return matches
}

func supplementaryUsageSelector(requirements labels.Requirements) labels.Selector {
	selector := labels.NewSelector()
	for i := range requirements {
		switch requirements[i].Key() {
		case xpv1.LabelKeyProviderName, xpv1.LabelKeyProviderKind:
		default:
			selector = selector.Add(requirements[i])
		}
	}
	return selector
}

func matchesUsage(obj client.Object, name, kind string) bool {
	switch usage := obj.(type) {
	case *cluster.ProviderConfigUsage:
		return kind == cluster.ProviderConfigKind && usage.GetProviderConfigReference().Name == name
	case *namespaced.ProviderConfigUsage:
		ref := usage.GetProviderConfigReference()
		return ref.Name == name && ref.Kind == kind
	default:
		return false
	}
}

func (c usageClient) isDeletingConfig(ctx context.Context, list client.ObjectList, kind, namespace, name string) (bool, error) {
	if deleting, ok := ctx.Value(usageDeletingKey{}).(*atomic.Bool); ok {
		return deleting.Load(), nil
	}
	obj := c.providerConfigObject(list, kind)
	if obj == nil {
		return false, nil
	}
	key := client.ObjectKey{Name: name}
	if c.scoped {
		key.Namespace = namespace
	}
	if err := c.reader.Get(ctx, key, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return !obj.GetDeletionTimestamp().IsZero(), nil
}

func (c usageClient) providerConfigObject(list client.ObjectList, kind string) client.Object {
	switch kind {
	case cluster.ProviderConfigKind:
		if _, isCluster := list.(*cluster.ProviderConfigUsageList); isCluster {
			return &cluster.ProviderConfig{}
		}
		return &namespaced.ProviderConfig{}
	case namespaced.ClusterProviderConfigKind:
		return &namespaced.ClusterProviderConfig{}
	default:
		return nil
	}
}

// ScopeUsage passes the reconciled config namespace and deletion state to its usage-list client.
func ScopeUsage(inner reconcile.Reconciler) reconcile.Reconciler {
	return reconcile.Func(func(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
		ctx = context.WithValue(ctx, usageNamespaceKey{}, req.Namespace)
		ctx = context.WithValue(ctx, usageDeletingKey{}, new(atomic.Bool))
		return inner.Reconcile(ctx, req)
	})
}

package controller

import (
	"context"
	"strings"
	"testing"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/providerconfig"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cluster "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/v1beta1"
	"github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/v1beta1"
)

func TestProviderConfigUsageListsUseCurrentNamespace(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1beta1.SchemeBuilder.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	usage := &v1beta1.ProviderConfigUsage{ObjectMeta: metav1.ObjectMeta{Namespace: "team-b", Name: "user"}}
	live := fake.NewClientBuilder().WithScheme(scheme).WithObjects(usage).Build()
	cache := fake.NewClientBuilder().WithScheme(scheme).Build()
	for _, tc := range []struct {
		namespace string
		scoped    bool
		want      int
	}{
		{"team-a", true, 0},
		{"team-b", true, 1},
		{"", false, 1},
	} {
		c := usageClient{Client: cache, reader: live, scoped: tc.scoped}
		inner := reconcile.Func(func(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
			list := &v1beta1.ProviderConfigUsageList{}
			if err := c.List(ctx, list); err != nil {
				return reconcile.Result{}, err
			}
			if len(list.Items) != tc.want {
				t.Errorf("usage list for namespace %q contains %d users, want %d", tc.namespace, len(list.Items), tc.want)
			}
			return reconcile.Result{}, nil
		})
		if _, err := ScopeUsage(inner).Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKey{Namespace: tc.namespace}}); err != nil {
			t.Fatal(err)
		}
	}
}

type testUsageManager struct {
	manager.Manager
	kube client.Client
}

func (m testUsageManager) GetClient() client.Client    { return m.kube }
func (m testUsageManager) GetAPIReader() client.Reader { return m.kube }
func (m testUsageManager) GetScheme() *runtime.Scheme  { return m.kube.Scheme() }

func TestProviderConfigAccountingUsesFullReference(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{cluster.SchemeBuilder.AddToScheme, v1beta1.SchemeBuilder.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	name := strings.Repeat("a", 32) + "." + strings.Repeat("b", 32)
	const namespace = "team"
	const orphan = "restored-orphan"
	const hashed = "sha256-fixture"
	owner := *metav1.NewControllerRef(&metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
		Name: "app", UID: "owner",
	}}, v1beta1.SchemeGroupVersion.WithKind("VirtualKey"))
	objectMeta := func(name, ns string, owned, labeled bool) metav1.ObjectMeta {
		m := metav1.ObjectMeta{Name: name, Namespace: ns}
		if owned {
			m.OwnerReferences = []metav1.OwnerReference{owner}
		}
		if labeled {
			m.Labels = map[string]string{xpv1.LabelKeyProviderName: hashed}
		}
		return m
	}

	for _, kinds := range []xpresource.ProviderConfigKinds{
		{Config: cluster.ProviderConfigGroupVersionKind, Usage: cluster.ProviderConfigUsageGroupVersionKind, UsageList: cluster.ProviderConfigUsageListGroupVersionKind},
		{Config: v1beta1.ProviderConfigGroupVersionKind, Usage: v1beta1.ProviderConfigUsageGroupVersionKind, UsageList: v1beta1.ProviderConfigUsageListGroupVersionKind},
		{Config: v1beta1.ClusterProviderConfigGroupVersionKind, Usage: v1beta1.ProviderConfigUsageGroupVersionKind, UsageList: v1beta1.ProviderConfigUsageListGroupVersionKind},
	} {
		t.Run(kinds.Config.String(), func(t *testing.T) {
			ctx := t.Context()
			pc := xpresource.MustCreateObject(kinds.Config, scheme).(xpresource.ProviderConfig)
			pc.GetObjectKind().SetGroupVersionKind(kinds.Config)
			pc.SetName(name)
			scoped := kinds.Config == v1beta1.ProviderConfigGroupVersionKind
			if scoped {
				pc.SetNamespace(namespace)
			}
			newUsage := func(meta metav1.ObjectMeta, refName, refKind string) client.Object {
				if kinds.Usage == cluster.ProviderConfigUsageGroupVersionKind {
					meta.Namespace = ""
					u := &cluster.ProviderConfigUsage{ObjectMeta: meta}
					u.SetProviderConfigReference(xpv1.Reference{Name: refName})
					return u
				}
				u := &v1beta1.ProviderConfigUsage{ObjectMeta: meta}
				u.SetProviderConfigReference(xpv1.ProviderConfigReference{Name: refName, Kind: refKind})
				return u
			}
			stale := newUsage(objectMeta(orphan, namespace, false, false), name, kinds.Config.Kind)
			objects := []client.Object{
				pc,
				stale,
				newUsage(objectMeta("hashed-user", namespace, true, true), name, kinds.Config.Kind),
				newUsage(objectMeta("unlabeled-user", namespace, true, false), name, kinds.Config.Kind),
				newUsage(objectMeta("hash-collision", namespace, true, true), name+"x", kinds.Config.Kind),
			}
			if kinds.Usage == v1beta1.ProviderConfigUsageGroupVersionKind {
				objects = append(objects, newUsage(objectMeta("other-kind", namespace, true, true), name, "OtherConfig"))
			}
			if scoped {
				objects = append(objects, newUsage(objectMeta("other-namespace", "different", true, true), name, kinds.Config.Kind))
			}

			kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(pc).WithObjects(objects...).Build()
			var r reconcile.Reconciler = providerconfig.NewReconciler(UsageManager(testUsageManager{kube: kube}, scoped), kinds)
			if scoped {
				r = ScopeUsage(r)
			}
			key := client.ObjectKeyFromObject(pc)
			if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
				t.Fatal(err)
			}
			if err := kube.Get(ctx, key, pc); err != nil || pc.GetUsers() != 2 {
				t.Fatalf("ProviderConfig users = %d, want 2 (%v)", pc.GetUsers(), err)
			}
			if err := kube.Get(ctx, client.ObjectKeyFromObject(stale), stale); !apierrors.IsNotFound(err) {
				t.Fatalf("orphan usage remains: %v", err)
			}
		})
	}
}

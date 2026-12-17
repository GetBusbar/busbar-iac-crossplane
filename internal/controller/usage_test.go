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
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cluster "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/v1beta1"
	"github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/v1beta1"
	"github.com/GetBusbar/busbar-iac-crossplane/internal/clients"
)

func TestProviderConfigUsageListsUseCurrentNamespace(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1beta1.SchemeBuilder.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	const configName = "tenant-config"
	usage := &v1beta1.ProviderConfigUsage{ObjectMeta: metav1.ObjectMeta{
		Namespace: "team-b", Name: "user", UID: "user",
		Labels: map[string]string{xpv1.LabelKeyProviderName: configName},
	}}
	usage.SetProviderConfigReference(xpv1.ProviderConfigReference{Name: configName, Kind: v1beta1.ProviderConfigKind})
	live := fake.NewClientBuilder().WithScheme(scheme).WithObjects(usage).Build()
	cache := fake.NewClientBuilder().WithScheme(scheme).Build()
	for _, tc := range []struct {
		namespace string
		scoped    bool
		want      int
	}{
		{testTeamANamespace, true, 0},
		{"team-b", true, 1},
		{"", false, 1},
	} {
		c := usageClient{Client: cache, reader: &filteredUsageReader{Reader: live, t: t}, scoped: tc.scoped}
		inner := reconcile.Func(func(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
			list := &v1beta1.ProviderConfigUsageList{}
			if err := c.List(ctx, list, client.MatchingLabels{
				xpv1.LabelKeyProviderName: configName,
				xpv1.LabelKeyProviderKind: v1beta1.ProviderConfigKind,
			}); err != nil {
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
	kube   client.Client
	reader client.Reader
}

func (m testUsageManager) GetClient() client.Client    { return m.kube }
func (m testUsageManager) GetAPIReader() client.Reader { return m.reader }
func (m testUsageManager) GetScheme() *runtime.Scheme  { return m.kube.Scheme() }

func TestProviderConfigAccountingUsesFullReference(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{cluster.SchemeBuilder.AddToScheme, v1beta1.SchemeBuilder.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	longName := strings.Repeat("a", 32) + "." + strings.Repeat("b", 32)
	for _, kinds := range []xpresource.ProviderConfigKinds{
		{Config: cluster.ProviderConfigGroupVersionKind, Usage: cluster.ProviderConfigUsageGroupVersionKind, UsageList: cluster.ProviderConfigUsageListGroupVersionKind},
		{Config: v1beta1.ProviderConfigGroupVersionKind, Usage: v1beta1.ProviderConfigUsageGroupVersionKind, UsageList: v1beta1.ProviderConfigUsageListGroupVersionKind},
		{Config: v1beta1.ClusterProviderConfigGroupVersionKind, Usage: v1beta1.ProviderConfigUsageGroupVersionKind, UsageList: v1beta1.ProviderConfigUsageListGroupVersionKind},
	} {
		for _, name := range []string{"short-config", longName} {
			t.Run(kinds.Config.String()+"/"+name, func(t *testing.T) {
				testUsageAccounting(t, scheme, kinds, name)
			})
		}
	}
}

func testUsageAccounting(t *testing.T, scheme *runtime.Scheme, kinds xpresource.ProviderConfigKinds, name string) {
	t.Helper()
	const namespace = "team"
	kind := kinds.Config.Kind
	pc := xpresource.MustCreateObject(kinds.Config, scheme).(xpresource.ProviderConfig)
	pc.GetObjectKind().SetGroupVersionKind(kinds.Config)
	pc.SetName(name)
	scoped := kinds.Config == v1beta1.ProviderConfigGroupVersionKind
	if scoped {
		pc.SetNamespace(namespace)
	}
	owner := *metav1.NewControllerRef(&metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
		Name: testAppName, UID: "owner",
	}}, v1beta1.SchemeGroupVersion.WithKind("VirtualKey"))
	newUsage := func(id, ns, refName, refKind string, labels map[string]string) client.Object {
		objMeta := metav1.ObjectMeta{
			Name: id, Namespace: ns, UID: types.UID(id), Labels: labels,
			OwnerReferences: []metav1.OwnerReference{owner},
		}
		if kinds.Usage == cluster.ProviderConfigUsageGroupVersionKind {
			objMeta.Namespace = ""
			u := &cluster.ProviderConfigUsage{ObjectMeta: objMeta}
			u.SetProviderConfigReference(xpv1.Reference{Name: refName})
			return u
		}
		u := &v1beta1.ProviderConfigUsage{ObjectMeta: objMeta}
		u.SetProviderConfigReference(xpv1.ProviderConfigReference{Name: refName, Kind: refKind})
		return u
	}
	hash := clients.ProviderConfigHash(kind, name)
	legacy := clients.LegacyProviderNameLabel(name)
	hashLabels := map[string]string{clients.ProviderConfigHashLabel: hash}
	legacyLabels := map[string]string{xpv1.LabelKeyProviderName: legacy}
	both := map[string]string{clients.ProviderConfigHashLabel: hash, xpv1.LabelKeyProviderName: legacy}
	stale := newUsage("restored-orphan", namespace, name, kind, hashLabels)
	stale.SetOwnerReferences(nil)
	objects := []client.Object{
		pc,
		stale,
		newUsage("dual-label-user", namespace, name, kind, both),
		newUsage("hash-only-user", namespace, name, kind, hashLabels),
		newUsage("legacy-user", namespace, name, kind, legacyLabels),
		newUsage("hash-collision", namespace, name+"x", kind, hashLabels),
	}
	if kinds.Usage == v1beta1.ProviderConfigUsageGroupVersionKind {
		otherKind := v1beta1.ProviderConfigKind
		if scoped {
			otherKind = v1beta1.ClusterProviderConfigKind
		}
		objects = append(objects, newUsage("other-kind", namespace, name, otherKind, legacyLabels))
	}
	if scoped {
		objects = append(objects, newUsage("other-namespace", "different", name, kind, hashLabels))
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(pc).WithObjects(objects...).Build()
	reader := &filteredUsageReader{Reader: kube, t: t}
	var r reconcile.Reconciler = providerconfig.NewReconciler(UsageManager(testUsageManager{kube: kube, reader: reader}, scoped), kinds)
	if scoped {
		r = ScopeUsage(r)
	}
	key := client.ObjectKeyFromObject(pc)
	if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	if err := kube.Get(t.Context(), key, pc); err != nil || pc.GetUsers() != 3 {
		t.Fatalf("ProviderConfig users = %d, want 3 (%v)", pc.GetUsers(), err)
	}
	if reader.calls != 2 {
		t.Fatalf("usage accounting sent %d List calls, want 2", reader.calls)
	}
	if err := kube.Get(t.Context(), client.ObjectKeyFromObject(stale), stale); !apierrors.IsNotFound(err) {
		t.Fatalf("orphan usage remains: %v", err)
	}
}

type filteredUsageReader struct {
	client.Reader
	t     *testing.T
	calls int
}

func (r *filteredUsageReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	r.t.Helper()
	r.calls++
	selector := (&client.ListOptions{}).ApplyOptions(opts).LabelSelector
	if selector == nil || selector.Empty() {
		r.t.Fatal("usage accounting made an unfiltered API-server List")
	}
	return r.Reader.List(ctx, list, opts...)
}

package controller

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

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

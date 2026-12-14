package providerconfig

import (
	"reflect"
	"strings"
	"testing"

	xpcontroller "github.com/crossplane/crossplane-runtime/v2/pkg/controller"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/upjet/v2/pkg/controller"
	"github.com/go-logr/logr/funcr"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/v1beta1"
	"github.com/GetBusbar/busbar-iac-crossplane/internal/testutil"
)

func newManager(t *testing.T, logged *[]string) ctrl.Manager {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1beta1.SchemeBuilder.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	logger := funcr.New(func(_, args string) { *logged = append(*logged, args) }, funcr.Options{})
	// The manager is never started, so no API server is contacted.
	mgr, err := ctrl.NewManager(&rest.Config{Host: "https://127.0.0.1:1"}, ctrl.Options{Scheme: scheme, Logger: logger, Metrics: metricsserver.Options{BindAddress: "0"}})
	if err != nil {
		t.Fatal(err)
	}
	return mgr
}

type gateRegistration struct {
	callback func()
	gvks     []schema.GroupVersionKind
}

// recordingGate keeps each registered callback so the test decides when it runs.
type recordingGate struct {
	registrations []gateRegistration
}

func (g *recordingGate) Register(callback func(), gvks ...schema.GroupVersionKind) {
	g.registrations = append(g.registrations, gateRegistration{callback: callback, gvks: gvks})
}

func (g *recordingGate) Set(schema.GroupVersionKind, bool) bool { return false }

func setupGatedAndOpen(t *testing.T, mgr ctrl.Manager) {
	t.Helper()
	g := &recordingGate{}
	if err := SetupGated(mgr, controller.Options{Options: xpcontroller.Options{Logger: logging.NewNopLogger(), Gate: g}}); err != nil {
		t.Fatal(err)
	}
	want := [][]schema.GroupVersionKind{
		{v1beta1.ClusterProviderConfigGroupVersionKind, v1beta1.ProviderConfigUsageGroupVersionKind},
		{v1beta1.ProviderConfigGroupVersionKind, v1beta1.ProviderConfigUsageGroupVersionKind},
	}
	got := make([][]schema.GroupVersionKind, len(g.registrations))
	for i, reg := range g.registrations {
		got[i] = reg.gvks
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("gated on %v; want %v", got, want)
	}
	for _, reg := range g.registrations {
		reg.callback()
	}
}

// Controller names are unique per process, which makes a second set-up of the
// same controllers observable.
func TestSetupGatedSetsUpOnceGVKsExist(t *testing.T) {
	if !testutil.RunInSubprocess(t) {
		return
	}
	var logged []string
	setupGatedAndOpen(t, newManager(t, &logged))
	if len(logged) != 0 {
		t.Fatalf("gated set-up logged %v; want a clean set-up", logged)
	}
	o := controller.Options{Options: xpcontroller.Options{Logger: logging.NewNopLogger()}}
	// Both sub-controllers must have been registered: verify each independently.
	if err := setupCluster(newManager(t, &logged), o); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("setupCluster() after the gate opened = %v; want duplicate controller error", err)
	}
	if err := setupNamespaced(newManager(t, &logged), o); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("setupNamespaced() after the gate opened = %v; want duplicate controller error", err)
	}

	// A failing gated set-up has no caller to return to, so it must be logged.
	// Both sub-setups are attempted independently, so both failures are logged.
	setupGatedAndOpen(t, newManager(t, &logged))
	if len(logged) != 2 {
		t.Fatalf("logged %v; want two gated set-up errors (one per sub-controller)", logged)
	}
	for _, entry := range logged {
		if !strings.Contains(entry, "unable to setup reconciler") || !strings.Contains(entry, "already exists") {
			t.Fatalf("unexpected log entry %q; want gated set-up error with 'already exists'", entry)
		}
	}
}

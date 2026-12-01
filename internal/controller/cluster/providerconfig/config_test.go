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

	"github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/v1beta1"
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

// recordingGate keeps the registered callback so the test decides when it runs.
type recordingGate struct {
	callback func()
	gvks     []schema.GroupVersionKind
}

func (g *recordingGate) Register(callback func(), gvks ...schema.GroupVersionKind) {
	g.callback, g.gvks = callback, gvks
}

func (g *recordingGate) Set(schema.GroupVersionKind, bool) bool { return false }

func setupGatedAndOpen(t *testing.T, mgr ctrl.Manager) {
	t.Helper()
	g := &recordingGate{}
	if err := SetupGated(mgr, controller.Options{Options: xpcontroller.Options{Logger: logging.NewNopLogger(), Gate: g}}); err != nil {
		t.Fatal(err)
	}
	if want := []schema.GroupVersionKind{v1beta1.ProviderConfigGroupVersionKind, v1beta1.ProviderConfigUsageGroupVersionKind}; !reflect.DeepEqual(g.gvks, want) {
		t.Fatalf("gated on %v; want %v", g.gvks, want)
	}
	g.callback()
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
	if err := Setup(newManager(t, &logged), o); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("Setup() after the gate opened = %v; want duplicate controller error", err)
	}

	// A failing gated set-up has no caller to return to, so it must be logged.
	setupGatedAndOpen(t, newManager(t, &logged))
	if len(logged) != 1 || !strings.Contains(logged[0], "unable to setup reconcilers") || !strings.Contains(logged[0], "already exists") {
		t.Fatalf("logged %v; want the gated set-up error", logged)
	}
}

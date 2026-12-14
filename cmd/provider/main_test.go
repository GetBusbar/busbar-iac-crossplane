package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/v2/pkg/statemetrics"
	"github.com/prometheus/client_golang/prometheus"
	authv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/GetBusbar/busbar-iac-crossplane/internal/controller"
	"github.com/GetBusbar/busbar-iac-crossplane/internal/testutil"
)

func TestGracefulShutdownCoversUnpublishedKeyRollback(t *testing.T) {
	const rollbackBudget = controller.UnpublishedKeyRollbackBudget
	var options ctrl.Options
	setGracefulShutdown(&options)
	if options.GracefulShutdownTimeout == nil || *options.GracefulShutdownTimeout <= rollbackBudget {
		t.Fatalf("manager graceful shutdown timeout must exceed %s", rollbackBudget)
	}
}

// fakeAPIServer answers the discovery and SelfSubjectAccessReview requests the
// provider makes before its manager starts. Every other request is a 404.
type fakeAPIServer struct {
	*httptest.Server
	allowed bool
	status  int

	mu    sync.Mutex
	verbs []string
}

func newFakeAPIServer(t *testing.T, allowed bool, status int) *fakeAPIServer {
	t.Helper()
	f := &fakeAPIServer{allowed: allowed, status: status}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeAPIServer) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/api":
		_, _ = io.WriteString(w, `{"kind":"APIVersions","versions":["v1"]}`)
	case r.URL.Path == "/apis":
		_, _ = io.WriteString(w, `{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"authorization.k8s.io","versions":[{"groupVersion":"authorization.k8s.io/v1","version":"v1"}],"preferredVersion":{"groupVersion":"authorization.k8s.io/v1","version":"v1"}}]}`)
	case r.URL.Path == "/apis/authorization.k8s.io/v1":
		_, _ = io.WriteString(w, `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"authorization.k8s.io/v1","resources":[{"name":"selfsubjectaccessreviews","singularName":"selfsubjectaccessreview","namespaced":false,"kind":"SelfSubjectAccessReview","verbs":["create"]}]}`)
	case r.URL.Path == "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews" && r.Method == http.MethodPost:
		if f.status != 0 {
			w.WriteHeader(f.status)
			_, _ = io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"injected failure","code":500}`)
			return
		}
		sar := &authv1.SelfSubjectAccessReview{}
		if err := json.NewDecoder(r.Body).Decode(sar); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.verbs = append(f.verbs, sar.Spec.ResourceAttributes.Group+"/"+sar.Spec.ResourceAttributes.Resource+":"+sar.Spec.ResourceAttributes.Verb)
		f.mu.Unlock()
		sar.Status.Allowed = f.allowed
		body, err := json.Marshal(sar)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write(body)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
	}
}

func (f *fakeAPIServer) reviewedVerbs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.verbs...)
}

func (f *fakeAPIServer) config() (*rest.Config, error) {
	return &rest.Config{Host: f.URL, ContentConfig: rest.ContentConfig{ContentType: "application/json"}}, nil
}

// terraformArgs are the flags without defaults.
var terraformArgs = []string{
	"--terraform-version=1.5.7",
	"--terraform-provider-source=getbusbar/busbar",
	"--terraform-provider-version=0.1.0",
}

// requiredArgs adds settings that keep the manager from binding real ports or
// loading webhook certificates.
func requiredArgs(extra ...string) []string {
	return append(append([]string{"--metrics-bind-address=0", "--certs-dir="}, terraformArgs...), extra...)
}

func cancelledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// shortContext stays live through the start-up checks and then stops the manager.
func shortContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestRunRejectsInvalidOptions(t *testing.T) {
	// The Makefile exports these, and kingpin accepts them in place of the flags.
	for _, name := range []string{"TERRAFORM_VERSION", "TERRAFORM_PROVIDER_SOURCE", "TERRAFORM_PROVIDER_VERSION"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	noConfig := func(t *testing.T) func() (*rest.Config, error) {
		return func() (*rest.Config, error) {
			t.Fatal("API server configuration requested for invalid options")
			return nil, nil
		}
	}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"missing required flags": {args: nil, want: "'--terraform-version'"},
		"unknown flag":           {args: requiredArgs("--no-such-flag"), want: "unknown long flag '--no-such-flag'"},
		"zero metric interval":   {args: requiredArgs("--poll-state-metric=0s"), want: "Invalid command-line options: poll-state-metric must be greater than zero"},
		"zero reconcile rate":    {args: requiredArgs("--max-reconcile-rate=0"), want: "Invalid command-line options: max-reconcile-rate must be greater than zero"},
	} {
		t.Run(name, func(t *testing.T) {
			err := run(cancelledContext(), tc.args, noConfig(t), prometheus.NewRegistry())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("run() error = %v; want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestRunReportsConfigError(t *testing.T) {
	cause := errors.New("no kubeconfig")
	err := run(cancelledContext(), requiredArgs(), func() (*rest.Config, error) { return nil, cause }, prometheus.NewRegistry())
	if !errors.Is(err, cause) || !strings.HasPrefix(err.Error(), "Cannot get API server rest config") {
		t.Fatalf("run() error = %v; want wrapped %v", err, cause)
	}
}

func TestRunReportsManagerError(t *testing.T) {
	invalid := func() (*rest.Config, error) {
		return &rest.Config{Host: "https://127.0.0.1:1", TLSClientConfig: rest.TLSClientConfig{CAData: []byte("not a certificate")}}, nil
	}
	err := run(cancelledContext(), requiredArgs(), invalid, prometheus.NewRegistry())
	if err == nil || !strings.HasPrefix(err.Error(), "Cannot create controller manager") {
		t.Fatalf("run() error = %v; want controller manager error", err)
	}
}

func TestRunReportsMetricRegistrationError(t *testing.T) {
	registry := prometheus.NewRegistry()
	registry.MustRegister(managed.NewMRMetricRecorder())
	server := newFakeAPIServer(t, true, 0)
	err := run(shortContext(t), requiredArgs(), server.config, registry)
	if err == nil || !strings.HasPrefix(err.Error(), "Cannot register managed resource metrics") {
		t.Fatalf("run() error = %v; want metric registration error", err)
	}
}

func TestRunReportsStateMetricRegistrationError(t *testing.T) {
	registry := prometheus.NewRegistry()
	registry.MustRegister(statemetrics.NewMRStateMetrics())
	server := newFakeAPIServer(t, true, 0)
	err := run(shortContext(t), requiredArgs(), server.config, registry)
	if err == nil || !strings.HasPrefix(err.Error(), "Cannot register managed resource state metrics") {
		t.Fatalf("run() error = %v; want state metric registration error", err)
	}
}

func TestRunReportsChangeLogConnectionError(t *testing.T) {
	server := newFakeAPIServer(t, true, 0)
	err := run(shortContext(t), requiredArgs("--enable-changelogs", "--changelogs-socket-path=%zz"), server.config, prometheus.NewRegistry())
	if err == nil || !strings.HasPrefix(err.Error(), "failed to create change logs client connection at %zz") {
		t.Fatalf("run() error = %v; want change log connection error", err)
	}
	if got := server.reviewedVerbs(); len(got) != 0 {
		t.Fatalf("reviewed verbs = %v; want none before the change log client exists", got)
	}
}

func TestRunReportsSafeStartPrecheckError(t *testing.T) {
	server := newFakeAPIServer(t, true, http.StatusInternalServerError)
	err := run(shortContext(t), requiredArgs(), server.config, prometheus.NewRegistry())
	if err == nil || !strings.HasPrefix(err.Error(), "SafeStart precheck failed") || !strings.Contains(err.Error(), "verb get") {
		t.Fatalf("run() error = %v; want SafeStart precheck error for the first verb", err)
	}
}

// Each isolated scenario retries registration in the same subprocess.
func TestRunSetsUpCRDGateForSafeStart(t *testing.T) {
	if !testutil.RunInSubprocess(t) {
		return
	}
	server := newFakeAPIServer(t, true, 0)
	registry := prometheus.NewRegistry()
	args := requiredArgs("--debug", "--enable-changelogs", "--changelogs-socket-path=/nonexistent/changelogs.sock")
	gate := &recordingGate{}
	if err := runWithGate(shortContext(t), args, server.config, registry, gate); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	want := []string{
		"apiextensions.k8s.io/customresourcedefinitions:get",
		"apiextensions.k8s.io/customresourcedefinitions:list",
		"apiextensions.k8s.io/customresourcedefinitions:watch",
	}
	if got := server.reviewedVerbs(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("reviewed verbs = %v; want %v", got, want)
	}
	for _, group := range []string{"busbar.busbar.crossplane.io", "busbar.busbar.m.crossplane.io"} {
		for _, kind := range []string{"Config", "Hook", "VirtualKey"} {
			gvk := schema.GroupVersionKind{Group: group, Version: "v1alpha1", Kind: kind}
			if !gate.registered(gvk) {
				t.Errorf("controller %s was not registered for SafeStart", gvk)
			}
		}
	}
	shared := schema.GroupVersion{Group: "busbar.m.crossplane.io", Version: "v1beta1"}
	for _, kind := range []string{"ProviderConfig", "ClusterProviderConfig"} {
		if !gate.registered(shared.WithKind(kind), shared.WithKind("ProviderConfigUsage")) {
			t.Errorf("SafeStart must gate %s independently with its usage CRD", kind)
		}
	}
	// The managed resource metrics must be registered with the supplied registry.
	if err := registry.Register(managed.NewMRMetricRecorder()); !errors.As(err, &prometheus.AlreadyRegisteredError{}) {
		t.Fatalf("managed resource metrics not registered: %v", err)
	}

	// A second set-up in the same process must report the clashing CRD gate.
	assertRegistrationClash(t, "Cannot setup CRD gate", func() error {
		return runWithGate(shortContext(t), args, server.config, prometheus.NewRegistry(), &recordingGate{})
	})
}

type recordingGate struct {
	dependencies [][]schema.GroupVersionKind
}

func (g *recordingGate) Register(_ func(), dependencies ...schema.GroupVersionKind) {
	g.dependencies = append(g.dependencies, dependencies)
}

func (g *recordingGate) Set(schema.GroupVersionKind, bool) bool {
	return false
}

func (g *recordingGate) registered(dependencies ...schema.GroupVersionKind) bool {
	for _, actual := range g.dependencies {
		if slices.Equal(actual, dependencies) {
			return true
		}
	}
	return false
}

func TestRunWithoutCRDWatchSetsUpControllersBeforeStart(t *testing.T) {
	if !testutil.RunInSubprocess(t) {
		return
	}
	// The busbar controllers are set up without the CRD gate; an unusable
	// metrics address then makes the manager fail to start.
	server := newFakeAPIServer(t, false, 0)
	args := append([]string{"--metrics-bind-address=not-a-host-port", "--certs-dir=", "--no-enable-management-policies"}, terraformArgs...)
	err := run(shortContext(t), args, server.config, prometheus.NewRegistry())
	if err == nil || !strings.HasPrefix(err.Error(), "Cannot start controller manager") {
		t.Fatalf("run() error = %v; want manager start error", err)
	}
	if got, want := server.reviewedVerbs(), []string{"apiextensions.k8s.io/customresourcedefinitions:get"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("reviewed verbs = %v; want %v", got, want)
	}

	// A second set-up in the same process must report the clashing controllers.
	assertRegistrationClash(t, "Cannot setup cluster-scoped busbar controllers", func() error {
		return run(shortContext(t), args, server.config, prometheus.NewRegistry())
	})
}

func TestProxyContextSurvivesManagerCancellation(t *testing.T) {
	managerCtx, stopManager := context.WithCancel(t.Context())
	defer stopManager()
	proxyCtx, stopProxy := newProxyContext(managerCtx)
	defer stopProxy()
	stopManager()
	if err := proxyCtx.Err(); err != nil {
		t.Fatalf("proxy stopped with manager context: %v", err)
	}
	stopProxy()
	if !errors.Is(proxyCtx.Err(), context.Canceled) {
		t.Fatalf("proxy context after explicit shutdown: %v", proxyCtx.Err())
	}
}

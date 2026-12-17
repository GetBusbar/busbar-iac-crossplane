package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadmeMatchesGracefulShutdownTimeout(t *testing.T) {
	readme, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("Set `terminationGracePeriodSeconds` to at least %d", int(gracefulShutdownTimeout.Seconds()))
	if !strings.Contains(string(readme), want) {
		t.Fatalf("README.md must match gracefulShutdownTimeout (%s): missing %q", gracefulShutdownTimeout, want)
	}
}

func TestMetricInterval(t *testing.T) {
	for _, interval := range []time.Duration{0, -time.Second} {
		if err := validateMetricInterval(interval); err == nil {
			t.Fatalf("accepted %s, which would panic in the state recorder ticker", interval)
		}
	}
	for _, interval := range []time.Duration{time.Nanosecond, 5 * time.Second} {
		if err := validateMetricInterval(interval); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMaxReconcileRate(t *testing.T) {
	for _, rate := range []int{0, -1, 1025, 1 << 31} {
		if err := validateMaxReconcileRate(rate); err == nil {
			t.Fatalf("accepted max-reconcile-rate %d, which never grants a reconcile token", rate)
		}
	}
	for _, rate := range []int{1, 10, 1024} {
		if err := validateMaxReconcileRate(rate); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDisabledMetricsOmitStateRecorderOptions(t *testing.T) {
	if got := recorderOptions("0", time.Second, nil, nil); got != nil {
		t.Fatal("disabled metrics enabled periodic state scans")
	}
	if got := recorderOptions(":8080", time.Second, nil, nil); got == nil || got.PollStateMetricInterval != time.Second {
		t.Fatal("serving metrics did not enable configured state scans")
	}
}

func TestCrossplaneCertsDir(t *testing.T) {
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{env: map[string]string{}, want: "/tls/server"},
		{env: map[string]string{webhookTLSCertDirEnvVar: "/webhook"}, want: "/webhook"},
		{env: map[string]string{webhookTLSCertDirEnvVar: "/webhook", tlsServerCertDirEnvVar: testServerPath}, want: testServerPath},
		{env: map[string]string{webhookTLSCertDirEnvVar: "/webhook", tlsServerCertDirEnvVar: testServerPath, certsDirEnvVar: "/certs"}, want: "/certs"},
		{env: map[string]string{certsDirEnvVar: "", tlsServerCertDirEnvVar: testServerPath}, want: testServerPath},
	} {
		if got := crossplaneCertsDir("/tls/server", func(name string) string { return tc.env[name] }); got != tc.want {
			t.Fatalf("crossplaneCertsDir(%v) = %q; want %q", tc.env, got, tc.want)
		}
	}
}

package clients

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
)

func TestStartManagedEgressProxyReportsUnexpectedServeFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, wait, err := startManagedEgressProxyWithListener(ctx, listener, "gateway.example.com", logging.NewNopLogger())
	if err != nil {
		t.Fatal(err)
	}

	// Closing the underlying listener externally simulates a fatal accept/serve failure
	// while the parent context is still active.
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	waitCtx, waitCancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer waitCancel()
	if err := wait(waitCtx); err == nil {
		t.Fatal("wait() returned nil after unexpected Serve exit; want error")
	}
}

func TestStartManagedEgressProxyNormalShutdownReturnsNil(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	_, wait, err := StartManagedEgressProxy(ctx, "gateway.example.com", logging.NewNopLogger())
	if err != nil {
		t.Fatal(err)
	}
	cancel()

	waitCtx, waitCancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer waitCancel()
	if err := wait(waitCtx); err != nil {
		t.Fatalf("wait() returned %v on normal shutdown; want nil", err)
	}
}

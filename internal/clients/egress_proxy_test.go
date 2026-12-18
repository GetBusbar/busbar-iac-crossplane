package clients

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
)

func TestEgressProxyRejectsRequests(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	raw, err := StartEgressProxy(ctx, "gateway.example.com", logging.NewNopLogger())
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(proxy.User.Username()+":"+password(proxy.User)))
	wrongPassword := "Basic " + base64.StdEncoding.EncodeToString([]byte(proxy.User.Username()+":wrong"))
	wrongUser := "Basic " + base64.StdEncoding.EncodeToString([]byte("other:"+password(proxy.User)))
	for _, tc := range []struct {
		method, target, auth string
		status               int
	}{
		{"GET", "http://gateway.example.com/", auth, http.StatusMethodNotAllowed},
		{http.MethodConnect, "gateway.example.com:443", "", http.StatusProxyAuthRequired},
		{http.MethodConnect, "gateway.example.com:443", wrongPassword, http.StatusProxyAuthRequired},
		{http.MethodConnect, "gateway.example.com:443", wrongUser, http.StatusProxyAuthRequired},
		{http.MethodConnect, "unauthorized.example.com:443", auth, http.StatusForbidden},
		{http.MethodConnect, "127.0.0.1:443", auth, http.StatusForbidden},
		{http.MethodConnect, "169.254.169.254:443", auth, http.StatusForbidden},
	} {
		if got := proxyStatus(t, proxy.Host, tc.method, tc.target, tc.auth); got != tc.status {
			t.Errorf("%s %s returned %d, want %d", tc.method, tc.target, got, tc.status)
		}
	}
}

// The default deployment has no allowlist, so the forbidden IP and hostname
// checks are the only authority-stage defence.
func TestEgressProxyRejectsNonPublicAuthorityWithoutAllowlist(t *testing.T) {
	var dials atomic.Int32
	proxy := &egressProxy{
		auth: "fixture",
		dial: func(_ context.Context, _, address string) (net.Conn, error) {
			dials.Add(1)
			return nil, fmt.Errorf("fixture refuses to dial %s", address)
		},
	}
	server := httptest.NewServer(proxy)
	defer server.Close()
	for _, target := range []string{
		"127.0.0.1:443",
		"[::1]:443",
		"169.254.169.254:443",
		"10.0.0.1:443",
		"[fec0::1]:443",
		"localhost:443",
		"metadata.google.internal:443",
		"kubernetes.default.svc:443",
	} {
		if _, err := connectDestination(target, ""); err == nil {
			t.Errorf("connectDestination(%q, \"\") = nil error; want rejection", target)
		}
		if got := proxyStatus(t, server.Listener.Addr().String(), http.MethodConnect, target, proxy.auth); got != http.StatusForbidden {
			t.Errorf("CONNECT %s returned %d, want %d", target, got, http.StatusForbidden)
		}
	}
	if n := dials.Load(); n != 0 {
		t.Fatalf("non-public CONNECT targets reached the dialer %d times, want 0", n)
	}
	// A public hostname passes the authority stage and reaches the dialer.
	if got := proxyStatus(t, server.Listener.Addr().String(), http.MethodConnect, "gateway.example.com:443", proxy.auth); got != http.StatusBadGateway || dials.Load() != 1 {
		t.Fatalf("CONNECT gateway.example.com:443 returned %d after %d dials, want %d after 1", got, dials.Load(), http.StatusBadGateway)
	}
}

func TestEgressDialRejectsResolvedPrivateAddresses(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	address := listener.Addr().String()
	dialer := newProxyDialer()
	if conn, err := dialer.DialContext(t.Context(), "tcp", address); err == nil {
		_ = conn.Close()
		t.Fatal("production dialer connected to a loopback listener")
	} else if !errors.Is(err, errEgressNotPublic) {
		t.Fatalf("expected dial-time policy rejection, got %v", err)
	}

	logged := &recordingLogger{}
	// Simulate an allowed hostname resolving to loopback without using DNS.
	proxy := &egressProxy{
		auth:      "fixture",
		allowlist: "gateway.example.com",
		dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", address)
		},
		log: logged,
	}
	server := httptest.NewServer(proxy)
	defer server.Close()
	if got := proxyStatus(t, server.Listener.Addr().String(), http.MethodConnect, "gateway.example.com:443", proxy.auth); got != http.StatusForbidden {
		t.Fatalf("policy-denied CONNECT status = %d, want %d", got, http.StatusForbidden)
	}
	if !logged.saw("Tenant egress dial failed", "policyDenied", true) {
		t.Fatalf("policy denial was not logged: %v", logged.snapshot())
	}
}

type recordingLogger struct {
	mu      sync.Mutex
	entries [][]any
}

func (l *recordingLogger) record(msg string, kv []any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, append([]any{msg}, kv...))
}

func (l *recordingLogger) Info(msg string, kv ...any)       { l.record(msg, kv) }
func (l *recordingLogger) Debug(msg string, kv ...any)      { l.record(msg, kv) }
func (l *recordingLogger) WithValues(...any) logging.Logger { return l }

func (l *recordingLogger) snapshot() [][]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.entries)
}

func (l *recordingLogger) saw(msg, key string, value any) bool {
	for _, entry := range l.snapshot() {
		if entry[0] != msg {
			continue
		}
		for i := 1; i+1 < len(entry); i += 2 {
			if entry[i] == key && entry[i+1] == value {
				return true
			}
		}
	}
	return false
}

func TestEgressProxyConnectRelaysTraffic(t *testing.T) {
	proxy := &egressProxy{
		auth:      "Basic " + base64.StdEncoding.EncodeToString([]byte("busbar:secret")),
		allowlist: "gateway.example.com,busbar.example.xn--p1ai",
		dial: func(_ context.Context, _, _ string) (net.Conn, error) {
			a, b := net.Pipe()
			go func() {
				defer b.Close()
				_, _ = io.Copy(b, b)
			}()
			return a, nil
		},
	}
	server := httptest.NewServer(proxy)
	defer server.Close()

	for _, target := range []string{"gateway.example.com:443", "busbar.example.xn--p1ai:443"} {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			conn.Close()
			t.Fatal(err)
		}
		if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n", target, target, proxy.auth); err != nil {
			conn.Close()
			t.Fatal(err)
		}
		br := bufio.NewReader(conn)
		res, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
		if err != nil {
			conn.Close()
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			conn.Close()
			t.Fatalf("CONNECT %s status = %d, want 200", target, res.StatusCode)
		}
		msg := "hello-tunnel\n"
		if _, err := io.WriteString(conn, msg); err != nil {
			conn.Close()
			t.Fatal(err)
		}
		got, err := br.ReadString('\n')
		conn.Close()
		if err != nil {
			t.Fatal(err)
		}
		if got != msg {
			t.Fatalf("CONNECT %s echoed %q, want %q", target, got, msg)
		}
	}
}

func proxyStatus(t *testing.T, proxy, method, target, auth string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", proxy)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	host := strings.TrimSuffix(strings.TrimPrefix(target, "http://"), "/")
	if _, err := fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\nConnection: close\r\n\r\n", method, target, host, auth); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	return res.StatusCode
}

func TestTenantTerraformEnvironment(t *testing.T) {
	env := tenantEnvironment([]string{
		"BUSBAR_ADMIN_TOKEN=admin", "BUSBAR_ENDPOINT=https://internal", "BUSBAR_CLIENT_CERT_PEM=cert",
		"BUSBAR_CLIENT_KEY_PEM=key", "BUSBAR_CA_CERT_PEM=ca", "BUSBAR_INSECURE=true",
		"BUSBAR_ALLOWED_ENDPOINT_HOSTS=gateway.example.com", "BUSBAR_FUTURE_SECRET=future",
		"NO_PROXY=*", "http_proxy=http://old", "TF_REATTACH_PROVIDERS=old", "TF_CLI_CONFIG_FILE=/mirror",
	}, "http://proxy")
	for _, line := range env {
		if strings.HasPrefix(line, "BUSBAR_") || strings.Contains(line, "old") || strings.HasSuffix(line, "=*") {
			t.Fatalf("ambient subprocess setting retained: %s", line)
		}
	}
	for _, want := range []string{"HTTP_PROXY=http://proxy", "HTTPS_PROXY=http://proxy", "http_proxy=http://proxy", "https_proxy=http://proxy", "NO_PROXY=", "no_proxy=", "TF_CLI_CONFIG_FILE=/mirror"} {
		key, _, _ := strings.Cut(want, "=")
		count := 0
		found := false
		for _, line := range env {
			if k, _, _ := strings.Cut(line, "="); k == key {
				count++
			}
			found = found || line == want
		}
		if !found || count != 1 {
			t.Errorf("env %s: found=%t count=%d (want 1)", want, found, count)
		}
	}
}

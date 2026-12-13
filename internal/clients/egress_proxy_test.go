package clients

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestEgressProxyRejectsRequests(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	raw, err := StartEgressProxy(ctx, "gateway.example.com")
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(proxy.User.Username()+":"+password(proxy.User)))
	for _, tc := range []struct {
		method, target, auth string
		status               int
	}{
		{"GET", "http://gateway.example.com/", auth, http.StatusMethodNotAllowed},
		{"CONNECT", "gateway.example.com:443", "", http.StatusProxyAuthRequired},
		{"CONNECT", "unauthorized.example.com:443", auth, http.StatusForbidden},
		{"CONNECT", "127.0.0.1:443", auth, http.StatusForbidden},
		{"CONNECT", "169.254.169.254:443", auth, http.StatusForbidden},
	} {
		if got := proxyStatus(t, proxy.Host, tc.method, tc.target, tc.auth); got != tc.status {
			t.Errorf("%s %s returned %d, want %d", tc.method, tc.target, got, tc.status)
		}
	}
}

func TestEgressDialRejectsResolvedPrivateAddresses(t *testing.T) {
	for _, address := range []string{"127.0.0.1:443", "10.0.0.1:443", "192.168.0.1:443", "169.254.169.254:443", "[::ffff:127.0.0.1]:443", "[fe80::1]:443"} {
		t.Run(address, func(t *testing.T) {
			checked := make(chan error, 1)
			dialer := net.Dialer{Timeout: time.Second, Control: func(network, destination string, conn syscall.RawConn) error {
				err := validateDialAddress(network, destination, conn)
				checked <- err
				return err
			}}
			// Resolve a permitted CONNECT hostname to the test destination,
			// then exercise the real dialer's socket Control hook.
			proxy := &egressProxy{
				auth:      "fixture",
				allowlist: "gateway.example.com",
				dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return dialer.DialContext(ctx, "tcp", address)
				},
			}
			server := httptest.NewServer(proxy)
			defer server.Close()
			if got := proxyStatus(t, server.Listener.Addr().String(), "CONNECT", "gateway.example.com:443", proxy.auth); got != http.StatusBadGateway {
				t.Fatalf("CONNECT status = %d", got)
			}
			select {
			case err := <-checked:
				if err == nil {
					t.Fatal("dial-time policy accepted a restricted address")
				}
			default:
				t.Fatal("dial-time policy was not called")
			}
		})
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
		"NO_PROXY=*", "http_proxy=http://old", "TF_REATTACH_PROVIDERS=old", "TF_CLI_CONFIG_FILE=/mirror",
	}, "http://proxy")
	for _, line := range env {
		if strings.HasPrefix(line, "BUSBAR_") || strings.Contains(line, "=old") || strings.HasSuffix(line, "=*") {
			t.Fatalf("ambient subprocess setting retained: %s", line)
		}
	}
	for _, want := range []string{"HTTP_PROXY=http://proxy", "HTTPS_PROXY=http://proxy", "http_proxy=http://proxy", "https_proxy=http://proxy", "NO_PROXY=", "no_proxy=", "TF_CLI_CONFIG_FILE=/mirror"} {
		found := false
		for _, line := range env {
			found = found || line == want
		}
		if !found {
			t.Errorf("missing %s", want)
		}
	}
}

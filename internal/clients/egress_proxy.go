package clients

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
)

// StartEgressProxy starts the authenticated CONNECT proxy for tenant workspaces.
func StartEgressProxy(ctx context.Context, allowlist string, logger ...logging.Logger) (string, error) {
	addr, _, err := StartManagedEgressProxy(ctx, allowlist, logger...)
	return addr, err
}

// StartManagedEgressProxy starts the authenticated CONNECT proxy and returns a
// supervision waiter that reports unexpected terminal Serve errors while
// treating normal shutdown via ctx as nil.
func StartManagedEgressProxy(ctx context.Context, allowlist string, logger ...logging.Logger) (string, func(context.Context) error, error) {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	return startManagedEgressProxyWithListener(ctx, listener, allowlist, logger...)
}

func startManagedEgressProxyWithListener(ctx context.Context, listener net.Listener, allowlist string, logger ...logging.Logger) (string, func(context.Context) error, error) {
	log := logging.NewNopLogger()
	if len(logger) > 0 && logger[0] != nil {
		log = logger[0]
	}
	access := url.UserPassword("busbar", rand.Text())
	dialer := newProxyDialer()
	proxy := &egressProxy{
		auth:      "Basic " + base64.StdEncoding.EncodeToString([]byte(access.Username()+":"+password(access))),
		allowlist: allowlist,
		dial:      dialer.DialContext,
		log:       log,
	}
	server := &http.Server{
		Handler:           proxy,
		ReadHeaderTimeout: 5 * time.Second,
		MaxHeaderBytes:    8192,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	errCh := make(chan error, 1)
	go func() {
		err := server.Serve(listener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Info("Namespaced egress proxy stopped unexpectedly", "error", err)
			errCh <- err
			return
		}
		close(errCh)
	}()
	context.AfterFunc(ctx, func() { _ = server.Close() })
	wait := func(runCtx context.Context) error {
		select {
		case err, ok := <-errCh:
			if ok && err != nil {
				return err
			}
			return nil
		case <-runCtx.Done():
			return nil
		}
	}
	return (&url.URL{Scheme: "http", Host: listener.Addr().String(), User: access}).String(), wait, nil
}

func password(access *url.Userinfo) string {
	value, _ := access.Password()
	return value
}

type egressProxy struct {
	auth      string
	allowlist string
	dial      func(context.Context, string, string) (net.Conn, error)
	log       logging.Logger
}

func newProxyDialer() *net.Dialer {
	return &net.Dialer{Timeout: 10 * time.Second, Control: validateDialAddress}
}

// errEgressNotPublic marks a dial refused by the tenant egress IP policy.
var errEgressNotPublic = errors.New("egress destination is not a public IP address")

func validateDialAddress(_, address string, _ syscall.RawConn) error {
	destination, err := netip.ParseAddrPort(address)
	if err != nil || isForbiddenIP(destination.Addr()) {
		return errEgressNotPublic
	}
	return nil
}

func (p *egressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		http.Error(w, "CONNECT required", http.StatusMethodNotAllowed)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Proxy-Authorization")), []byte(p.auth)) != 1 {
		w.Header().Set("Proxy-Authenticate", `Basic realm="busbar egress"`)
		http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
		return
	}
	target, err := connectDestination(r.RequestURI, p.allowlist)
	if err != nil {
		http.Error(w, "egress destination denied", http.StatusForbidden)
		return
	}
	upstream, err := p.dial(r.Context(), "tcp", target)
	if err != nil {
		denied := errors.Is(err, errEgressNotPublic)
		if p.log != nil {
			p.log.Info("Tenant egress dial failed", "target", target, "policyDenied", denied, "error", err)
		}
		if denied {
			http.Error(w, "egress destination denied", http.StatusForbidden)
			return
		}
		http.Error(w, "egress dial failed", http.StatusBadGateway)
		return
	}
	defer upstream.Close() //nolint:errcheck // tunnel teardown
	tunnel(w, r.Context(), upstream)
}

func tunnel(w http.ResponseWriter, ctx context.Context, upstream net.Conn) {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "tunneling unavailable", http.StatusInternalServerError)
		return
	}
	downstream, buffered, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer downstream.Close() //nolint:errcheck // tunnel teardown
	if _, err := buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	if err := buffered.Flush(); err != nil {
		return
	}
	stop := context.AfterFunc(ctx, func() {
		_ = upstream.Close()
		_ = downstream.Close()
	})
	defer stop()
	go func() {
		_, _ = io.Copy(upstream, buffered)
		_ = upstream.Close()
	}()
	_, _ = io.Copy(downstream, upstream)
}

func connectDestination(authority, allowlist string) (string, error) {
	host, port, err := net.SplitHostPort(authority)
	if err != nil {
		return "", err
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 || strings.ContainsAny(host, "/@?#%") || strings.IndexFunc(host, isInvalidURLRune) >= 0 {
		return "", errors.New("invalid CONNECT authority")
	}
	normalized := strings.ToLower(strings.TrimSuffix(host, "."))
	if err := validateNamespacedHost(normalized, allowlist); err != nil {
		return "", err
	}
	return net.JoinHostPort(host, port), nil
}

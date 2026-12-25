package clients

import (
	"strings"
	"testing"
)

// X1: Namespaced tenant hostnames enforce RFC 1123 length and character bounds.
func TestParseNamespacedHostBounds(t *testing.T) {
	valid := []string{
		"https://gateway.example.com",
		"https://gw-1.team-a.example.com:8443/",
		"https://203.0.113.10",
	}
	for _, raw := range valid {
		if _, err := parseNamespacedHost(raw); err != nil {
			t.Errorf("parseNamespacedHost(%q) failed unexpectedly: %v", raw, err)
		}
	}

	overlong := "https://" + strings.Repeat("a.", 130) + "example.com"
	overlongLabel := "https://" + strings.Repeat("a", 64) + ".example.com"
	invalid := []string{
		overlong,
		overlongLabel,
		"https://-bad.example.com",
		"https://bad-.example.com",
		"https://bad_host.example.com",
		"https://bad..example.com",
	}
	for _, raw := range invalid {
		if host, err := parseNamespacedHost(raw); err == nil {
			t.Errorf("parseNamespacedHost(%q) = %q, want error", raw, host)
		}
	}
}

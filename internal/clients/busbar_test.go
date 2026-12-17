package clients

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseCredentials(t *testing.T) {
	for _, input := range []string{`{"endpoint":"https://example.test","token":"secret","insecure":true}`, `{"endpoint":"https://example.test","token":"secret","insecure":"true"}`, `{"endpoint":"https://example.test","token":"secret","insecure":"1"}`} {
		got, err := parseCredentials([]byte(input))
		want := map[string]any{keyEndpoint: "https://example.test", keyToken: "secret", "insecure": true}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("parseCredentials(%s) = %v, %v; want %v", input, got, err, want)
		}
	}
	got, err := parseCredentials([]byte(`{"insecure":false,"client_cert_pem":"cert","client_key_pem":"private-key","ca_cert_pem":"CA"}`))
	if err != nil || got["insecure"] != false || got["client_cert_pem"] != "cert" || got["client_key_pem"] != "private-key" || got["ca_cert_pem"] != "CA" {
		t.Fatal("TLS credentials did not round-trip")
	}
	for _, input := range []string{`{"insecure":"secret-invalid"}`, `{"token":123}`, `{"token":{"secret-invalid":true}}`, `{"token":"secret-invalid"`} {
		_, err := parseCredentials([]byte(input))
		if err == nil {
			t.Fatal("invalid credential accepted")
		}
		if strings.Contains(err.Error(), "secret-invalid") {
			t.Fatal("credential leaked in error")
		}
	}
}

// Only the Terraform provider's configuration attributes are forwarded; any
// other key in the credential Secret stays out of the provider block.
func TestParseCredentialsIgnoresUnknownKeys(t *testing.T) {
	got, err := parseCredentials([]byte(`{"endpoint":"https://example.test","token":"secret","ca_cert":"CA","proxy_url":"http://proxy.test"}`))
	if want := map[string]any{keyEndpoint: "https://example.test", keyToken: "secret"}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("parseCredentials() = %v, %v; want %v", got, err, want)
	}
}

func TestParseCredentialsLegacyFalseAndEmptyValues(t *testing.T) {
	for _, input := range []string{`{"insecure":"false"}`, `{"insecure":"0"}`, `{"insecure":false}`} {
		got, err := parseCredentials([]byte(input))
		if err != nil || !reflect.DeepEqual(got, map[string]any{"insecure": false}) {
			t.Fatalf("parseCredentials(%s) = %v, %v; want insecure=false", input, got, err)
		}
	}
	// Empty strings and nulls mean "not set" and are left to the provider's defaults.
	got, err := parseCredentials([]byte(`{"endpoint":"","token":null,"insecure":"","ca_cert_pem":"CA"}`))
	if err != nil || !reflect.DeepEqual(got, map[string]any{"ca_cert_pem": "CA"}) {
		t.Fatalf("parseCredentials() = %v, %v; want only ca_cert_pem", got, err)
	}
}

func TestParseCredentialsRejectsNonBooleanInsecure(t *testing.T) {
	for _, input := range []string{`{"insecure":2}`, `{"insecure":["true"]}`, `{"insecure":"yes"}`} {
		if _, err := parseCredentials([]byte(input)); err == nil || err.Error() != "insecure must be a boolean" {
			t.Fatalf("parseCredentials(%s) error = %v; want insecure must be a boolean", input, err)
		}
	}
}

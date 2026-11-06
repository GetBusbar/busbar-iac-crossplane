package main

import (
	"errors"
	"time"
)

func validateMetricInterval(interval time.Duration) error {
	if interval <= 0 {
		return errors.New("poll-state-metric must be greater than zero")
	}
	return nil
}

func validateMaxReconcileRate(rate int) error {
	if rate <= 0 {
		return errors.New("max-reconcile-rate must be greater than zero")
	}
	return nil
}

// crossplaneCertsDir returns the TLS certificates directory Crossplane provides
// through the environment (CERTS_DIR, then TLS_SERVER_CERTS_DIR, then the
// older WEBHOOK_TLS_CERT_DIR), or fallback when none is set.
func crossplaneCertsDir(fallback string, getenv func(string) string) string {
	for _, name := range []string{certsDirEnvVar, tlsServerCertDirEnvVar, webhookTLSCertDirEnvVar} {
		if dir := getenv(name); dir != "" {
			return dir
		}
	}
	return fallback
}

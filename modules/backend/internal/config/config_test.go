// SPDX-License-Identifier: AGPL-3.0-or-later
package config

import (
	"strings"
	"testing"
)

// realProdEnv sets the env vars a non-development deployment needs so that a
// Load() call only fails on the specific guard under test.
func realProdEnv(t *testing.T, env string) {
	t.Helper()
	t.Setenv("PGBC_ENV", env)
	t.Setenv("PGBC_SESSION_SECRET", strings.Repeat("s", minSessionSecretLen))
	t.Setenv("PGBC_OIDC_CLIENT_SECRET", "a-real-client-secret")
	t.Setenv("PGBC_OIDC_ISSUER", "https://idp.example.com")
	t.Setenv("DATABASE_URL", "postgres://app:strongpw@db:5432/app?sslmode=require")
	t.Setenv("PGBC_UI_BASE_URL", "https://console.example.com")
}

func TestLoad_DevelopmentAllowsDefaults(t *testing.T) {
	t.Setenv("PGBC_ENV", "development")
	// Clear anything the CI env might inject.
	t.Setenv("PGBC_SESSION_SECRET", "")
	t.Setenv("PGBC_OIDC_CLIENT_SECRET", "")
	t.Setenv("PGBC_OIDC_ISSUER", "")
	t.Setenv("DATABASE_URL", "")
	if _, err := Load(); err != nil {
		t.Fatalf("development should accept dev defaults: %v", err)
	}
}

func TestLoad_StagingRejectsDevSecrets(t *testing.T) {
	// staging is NOT development → dev defaults must be refused (I14).
	t.Setenv("PGBC_ENV", "staging")
	t.Setenv("PGBC_SESSION_SECRET", "")
	if _, err := Load(); err == nil {
		t.Fatal("staging must require PGBC_SESSION_SECRET")
	}
}

func TestLoad_SessionSecretMinLength(t *testing.T) {
	realProdEnv(t, "production")
	t.Setenv("PGBC_SESSION_SECRET", "tooshort")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "at least") {
		t.Fatalf("expected min-length rejection, got %v", err)
	}
}

func TestLoad_RejectsNonTLSIssuer(t *testing.T) {
	realProdEnv(t, "production")
	t.Setenv("PGBC_OIDC_ISSUER", "http://idp.internal/realm") // non-localhost http://
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("expected non-TLS issuer rejection, got %v", err)
	}
}

func TestLoad_RejectsDevOIDCSecretInStaging(t *testing.T) {
	realProdEnv(t, "staging")
	t.Setenv("PGBC_OIDC_CLIENT_SECRET", "pgbelaycrew-dev-secret")
	if _, err := Load(); err == nil {
		t.Fatal("dev OIDC secret must be rejected outside development")
	}
}

func TestLoad_ProductionHappyPath(t *testing.T) {
	realProdEnv(t, "production")
	if _, err := Load(); err != nil {
		t.Fatalf("valid production config rejected: %v", err)
	}
}

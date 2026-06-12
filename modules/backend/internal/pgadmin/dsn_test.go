// SPDX-License-Identifier: AGPL-3.0-or-later
package pgadmin

import (
	"os"
	"strings"
	"testing"
)

func TestDSN_DevDefaults(t *testing.T) {
	os.Unsetenv("PGBC_ENV")
	os.Unsetenv("PGBC_PG_SUPERUSER_PASSWORD")
	os.Unsetenv("PGBC_PG_SSLMODE")
	dsn, err := DSN("pg-a", "5432", "postgres", "connect_timeout=2")
	if err != nil {
		t.Fatalf("dev DSN err: %v", err)
	}
	if !strings.Contains(dsn, "sslmode=disable") || !strings.Contains(dsn, "connect_timeout=2") {
		t.Errorf("unexpected dev dsn: %s", dsn)
	}
}

// Production accepts the default password and an explicit sslmode=disable:
// both are the admin's decision, not the console's. The only production
// difference that remains is the sslmode *default* ("require").
func TestDSN_ProdAllowsDefaultPassword(t *testing.T) {
	t.Setenv("PGBC_ENV", "production")
	os.Unsetenv("PGBC_PG_SUPERUSER_PASSWORD")
	os.Unsetenv("PGBC_PG_SSLMODE")
	dsn, err := DSN("pg-a", "5432", "postgres")
	if err != nil {
		t.Fatalf("production must accept the default password (admin's call): %v", err)
	}
	if !strings.Contains(dsn, "sslmode=require") {
		t.Errorf("production default sslmode must stay require: %s", dsn)
	}
}

func TestDSN_ProdAllowsExplicitSSLDisable(t *testing.T) {
	t.Setenv("PGBC_ENV", "production")
	t.Setenv("PGBC_PG_SUPERUSER_PASSWORD", "s3cret")
	t.Setenv("PGBC_PG_SSLMODE", "disable")
	dsn, err := DSN("pg-a", "5432", "postgres")
	if err != nil || !strings.Contains(dsn, "sslmode=disable") {
		t.Errorf("production must honour an explicit sslmode=disable: err=%v dsn=%s", err, dsn)
	}
}

func TestDSN_ProdOK(t *testing.T) {
	t.Setenv("PGBC_ENV", "production")
	t.Setenv("PGBC_PG_SUPERUSER_PASSWORD", "s3cret")
	t.Setenv("PGBC_PG_SSLMODE", "require")
	dsn, err := DSN("pg-a", "5432", "postgres")
	if err != nil || !strings.Contains(dsn, "sslmode=require") {
		t.Errorf("prod dsn err=%v dsn=%s", err, dsn)
	}
}

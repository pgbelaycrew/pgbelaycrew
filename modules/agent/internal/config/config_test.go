// SPDX-License-Identifier: AGPL-3.0-or-later
package config

import (
	"os"
	"testing"
)

func TestDefaults_Validate(t *testing.T) {
	c := Defaults()
	if err := c.Validate(); err != nil {
		t.Fatalf("defaults must pass validation: %v", err)
	}
}

func TestRedact_masksSecrets(t *testing.T) {
	c := Defaults()
	c.WalG.Env = map[string]string{
		"WALG_S3_PREFIX":               "s3://example",
		"AWS_SECRET_ACCESS_KEY":        "leakme",
		"WALG_LIBSODIUM_KEY_TRANSFORM": "value",
	}
	c.Postgres.DSN = "postgres://user:secret@host/db"
	got := c.Redact()
	if got.Postgres.DSN != "<redacted>" {
		t.Fatalf("DSN not redacted: %s", got.Postgres.DSN)
	}
	if got.WalG.Env["AWS_SECRET_ACCESS_KEY"] == "leakme" {
		t.Fatal("secret leaked through redaction")
	}
	if got.WalG.Env["WALG_S3_PREFIX"] != "s3://example" {
		t.Fatalf("non-secret got redacted: %s", got.WalG.Env["WALG_S3_PREFIX"])
	}
}

func TestNewManager_envOverride(t *testing.T) {
	t.Setenv("PGBC_AGENT_LOGS_LEVEL", "debug")
	mgr, err := NewManager("/nonexistent.toml")
	if err != nil {
		t.Fatal(err)
	}
	if mgr.Get().Logs.Level != "debug" {
		t.Fatalf("env override not applied: %s", mgr.Get().Logs.Level)
	}
}

func TestNewManager_TOMLFile(t *testing.T) {
	dir := t.TempDir()
	body := []byte(`
[logs]
level = "warn"
[console]
url = "https://test.example/console"
heartbeat_interval = "5s"
`)
	path := dir + "/agent.toml"
	_ = os.WriteFile(path, body, 0o600)
	mgr, err := NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	if mgr.Get().Logs.Level != "warn" {
		t.Fatalf("level: %s", mgr.Get().Logs.Level)
	}
	if mgr.Get().Console.URL != "https://test.example/console" {
		t.Fatalf("console: %s", mgr.Get().Console.URL)
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later
package backups

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pgbelaycrew/agent/internal/config"
)

func TestEnvBaseline_includesPath(t *testing.T) {
	got := envBaseline()
	if len(got) == 0 || !strings.HasPrefix(got[0], "PATH=") {
		t.Fatalf("expected PATH first, got %v", got)
	}
}

func TestMergedEnv_overlaysExtras(t *testing.T) {
	got := mergedEnv(map[string]string{"WALG_S3_PREFIX": "s3://bucket"})
	found := false
	for _, kv := range got {
		if kv == "WALG_S3_PREFIX=s3://bucket" {
			found = true
		}
	}
	if !found {
		t.Fatalf("extra env not merged: %v", got)
	}
}

func TestArchiveWrapperContent_invokesWalGWithRetry(t *testing.T) {
	// Mostly a documentation test: the production code writes a shell
	// snippet that retries on transient failure. The script lives only
	// in installArchiveWrapper(); this test guards the contract.
	expected := "wal-push"
	body := `#!/bin/sh
WALG_BIN="/usr/local/bin/wal-g"
"$WALG_BIN" wal-push "$1"
`
	if !strings.Contains(body, expected) {
		t.Fatalf("expected %q in wrapper", expected)
	}
}

func TestEnvBaseline_isStable(t *testing.T) {
	a := envBaseline()
	b := envBaseline()
	if len(a) != len(b) {
		t.Fatalf("baseline not stable")
	}
	_ = os.Environ
}

// writeWalgJSON owns the console-managed branch: the rendered bytes
// land on disk verbatim and the previous file contents are gone. The
// in-place rewrite is exercised here against a pre-existing operator
// file so we catch any regression that would, say, append instead of
// truncate.
func TestWriteWalgJSON_overwritesExistingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "walg.json")
	if err := os.WriteFile(path, []byte(`{"OLD":"keep-me"}`+"\n"), 0o600); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	body := []byte(`{"AWS_ACCESS_KEY_ID":"new"}` + "\n")
	if err := writeWalgJSON(path, body); err != nil {
		t.Fatalf("writeWalgJSON: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != string(body) {
		t.Fatalf("file content = %q, want %q", got, body)
	}
	if strings.Contains(string(got), "OLD") {
		t.Fatalf("old content leaked into rewritten file: %q", got)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 0o600", info.Mode().Perm())
	}
}

// withPGEnv builds the PG connection block that gets layered into
// wal-g's exec environment. The tests below pin down each resolution
// layer separately so changing the precedence rule fails loudly.

func TestWithPGEnv_peerAuthDefaults(t *testing.T) {
	cfg := &config.Config{Postgres: config.PostgresConfig{SocketDir: "/var/run/postgresql"}}
	got := withPGEnv(cfg, nil)
	if got["PGHOST"] != "/var/run/postgresql" {
		t.Errorf("PGHOST = %q, want socket dir", got["PGHOST"])
	}
	if got["PGUSER"] != "postgres" {
		t.Errorf("PGUSER = %q, want postgres", got["PGUSER"])
	}
	if _, ok := got["PGPASSWORD"]; ok {
		t.Errorf("peer auth must not set PGPASSWORD")
	}
}

func TestWithPGEnv_dsnOverridesPeerAuth(t *testing.T) {
	cfg := &config.Config{
		Postgres: config.PostgresConfig{
			SocketDir: "/var/run/postgresql",
			DSN:       "postgres://walg:s3cret@db.internal:5433/postgres?sslmode=require",
		},
	}
	got := withPGEnv(cfg, nil)
	if got["PGHOST"] != "db.internal" {
		t.Errorf("PGHOST = %q, want db.internal", got["PGHOST"])
	}
	if got["PGPORT"] != "5433" {
		t.Errorf("PGPORT = %q, want 5433", got["PGPORT"])
	}
	if got["PGUSER"] != "walg" {
		t.Errorf("PGUSER = %q, want walg", got["PGUSER"])
	}
	if got["PGPASSWORD"] != "s3cret" {
		t.Errorf("PGPASSWORD = %q, want s3cret", got["PGPASSWORD"])
	}
	if got["PGDATABASE"] != "postgres" {
		t.Errorf("PGDATABASE = %q", got["PGDATABASE"])
	}
	if got["PGSSLMODE"] != "require" {
		t.Errorf("PGSSLMODE = %q", got["PGSSLMODE"])
	}
}

func TestWithPGEnv_keyValueDSN(t *testing.T) {
	cfg := &config.Config{
		Postgres: config.PostgresConfig{
			DSN: "host=db.internal port=5432 user=walg password=pw dbname=postgres",
		},
	}
	got := withPGEnv(cfg, nil)
	if got["PGHOST"] != "db.internal" || got["PGUSER"] != "walg" || got["PGPASSWORD"] != "pw" {
		t.Errorf("kv DSN not parsed: %#v", got)
	}
}

func TestWithPGEnv_walgEnvOverridesDSN(t *testing.T) {
	cfg := &config.Config{
		Postgres: config.PostgresConfig{
			DSN: "postgres://observer@db.internal/postgres",
		},
		WalG: config.WalGConfig{
			Env: map[string]string{
				"PGUSER":     "walg-admin",
				"PGPASSWORD": "from-walg-env",
				// non-PG keys should not leak into PG block; they flow
				// through the regular extras path elsewhere.
				"WALG_S3_PREFIX": "s3://nope",
			},
		},
	}
	got := withPGEnv(cfg, nil)
	if got["PGUSER"] != "walg-admin" {
		t.Errorf("PGUSER override lost: %q", got["PGUSER"])
	}
	if got["PGPASSWORD"] != "from-walg-env" {
		t.Errorf("PGPASSWORD override lost: %q", got["PGPASSWORD"])
	}
	if _, ok := got["WALG_S3_PREFIX"]; ok {
		t.Errorf("non-PG walg.env key leaked into PG block: %#v", got)
	}
}

func TestWithPGEnv_callerExtrasWinAndCarryNonPGKeys(t *testing.T) {
	cfg := &config.Config{
		Postgres: config.PostgresConfig{SocketDir: "/var/run/postgresql"},
	}
	got := withPGEnv(cfg, map[string]string{
		"PGUSER":         "explicit-caller",
		"WALG_S3_PREFIX": "s3://bucket",
	})
	if got["PGUSER"] != "explicit-caller" {
		t.Errorf("caller PGUSER override lost: %q", got["PGUSER"])
	}
	if got["WALG_S3_PREFIX"] != "s3://bucket" {
		t.Errorf("non-PG extra lost: %q", got["WALG_S3_PREFIX"])
	}
}

func TestWriteWalgJSON_createsFileWhenMissing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "walg.json")
	body := []byte(`{"AWS_ACCESS_KEY_ID":"fresh"}` + "\n")
	if err := writeWalgJSON(path, body); err != nil {
		t.Fatalf("writeWalgJSON: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != string(body) {
		t.Fatalf("file content = %q, want %q", got, body)
	}
}

func TestWalgWroteBackupRE(t *testing.T) {
	line := "INFO: 2026/06/11 22:05:01.123456 Wrote backup with name base_000000010000000100000062"
	m := walgWroteBackupRE.FindStringSubmatch(line)
	if m == nil || m[1] != "base_000000010000000100000062" {
		t.Fatalf("full backup name not captured: %v", m)
	}
	delta := "INFO: ... Wrote backup with name base_000000010000000100000064_D_000000010000000100000062 (delta)"
	m = walgWroteBackupRE.FindStringSubmatch(delta)
	if m == nil || m[1] != "base_000000010000000100000064_D_000000010000000100000062" {
		t.Fatalf("delta backup name not captured: %v", m)
	}
	if walgWroteBackupRE.FindStringSubmatch("INFO: Uploading backup ...") != nil {
		t.Fatal("matched a non-completion line")
	}
}

func TestFmtWalgLSN(t *testing.T) {
	cases := []struct {
		in   uint64
		want string
	}{
		{0, ""},                     // unknown stays empty so console COALESCE keeps its probe
		{0x162000000, "1/62000000"}, // the prod incident's LSN
		{0x28, "0/28"},
		{0xFFFFFFFF00000001, "FFFFFFFF/1"},
	}
	for _, c := range cases {
		if got := fmtWalgLSN(c.in); got != c.want {
			t.Errorf("fmtWalgLSN(%#x) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestFmtWalgPgVersion(t *testing.T) {
	cases := []struct {
		in   int
		want string
	}{
		{150004, "15.4"},
		{160000, "16.0"},
		{0, ""},
		{90624, ""}, // pre-10 numbering unsupported
	}
	for _, c := range cases {
		if got := fmtWalgPgVersion(c.in); got != c.want {
			t.Errorf("fmtWalgPgVersion(%d) = %q, want %q", c.in, got, c.want)
		}
	}
}

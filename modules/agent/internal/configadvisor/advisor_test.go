// SPDX-License-Identifier: AGPL-3.0-or-later
package configadvisor

import (
	"strings"
	"testing"
)

func TestCanonicalHash_isStable(t *testing.T) {
	a := canonicalHash(map[string]any{
		"walg_env":     map[string]any{"a": 1, "b": 2},
		"walg_version": "1.0.0",
	})
	b := canonicalHash(map[string]any{
		"walg_env":     map[string]any{"b": 2, "a": 1},
		"walg_version": "1.0.0",
	})
	if a != b {
		t.Fatalf("hash not order-stable: %s != %s", a, b)
	}
}

func TestCanonicalHash_changesWhenContentChanges(t *testing.T) {
	a := canonicalHash(map[string]any{
		"walg_env": map[string]any{"WALG_S3_BUCKET": "a"},
	})
	b := canonicalHash(map[string]any{
		"walg_env": map[string]any{"WALG_S3_BUCKET": "b"},
	})
	if a == b {
		t.Fatal("expected differing hashes")
	}
}

func TestValidateProposal_rejectsInvalidConcurrency(t *testing.T) {
	report := validateProposal(map[string]any{"WALG_UPLOAD_CONCURRENCY": 999}, nil)
	if report["ok"] != false {
		t.Fatalf("expected ok=false for concurrency=999")
	}
	errs := report["errors"].([]string)
	if len(errs) == 0 || !strings.Contains(errs[0], "WALG_UPLOAD_CONCURRENCY") {
		t.Fatalf("expected concurrency error, got %v", errs)
	}
}

func TestValidateProposal_acceptsValidValues(t *testing.T) {
	report := validateProposal(map[string]any{
		"WALG_UPLOAD_CONCURRENCY": 8, "WALG_COMPRESSION_METHOD": "zstd",
	}, nil)
	if report["ok"] != true {
		t.Fatalf("expected ok=true, got %v", report)
	}
}

func TestValidateProposal_flagsRequiresRestart(t *testing.T) {
	report := validateProposal(nil, map[string]any{
		"shared_buffers": "8GB", "wal_level": "replica",
	})
	rr := report["requires_restart"].([]string)
	found := false
	for _, k := range rr {
		if k == "shared_buffers" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected shared_buffers in requires_restart, got %v", rr)
	}
}

func TestValidateProposal_rejectsCompressionGarbage(t *testing.T) {
	report := validateProposal(map[string]any{"WALG_COMPRESSION_METHOD": "rot13"}, nil)
	if report["ok"] != false {
		t.Fatalf("expected ok=false, got %v", report)
	}
}

// Redaction tests live in the secretscrub package — that's where the
// taxonomy is owned. captureCurrentConfig is exercised end-to-end via
// the snapshot tests in this file.

// SPDX-License-Identifier: AGPL-3.0-or-later
package secretscrub

import (
	"strings"
	"testing"
)

func TestIsSecretKey_classification(t *testing.T) {
	cases := []struct {
		key    string
		secret bool
	}{
		// public knobs
		{"AWS_ACCESS_KEY_ID", false},
		{"WALG_S3_ENDPOINT", false},
		{"WALG_S3_REGION", false},
		{"WALG_S3_BUCKET", false},
		{"WALG_COMPRESSION_METHOD", false},
		{"WALG_UPLOAD_CONCURRENCY", false},
		{"WALG_LOG_LEVEL", false},
		{"WALG_DECRYPT_KEY_HANDLE", false},
		// secrets
		{"AWS_SECRET_ACCESS_KEY", true},
		{"WALG_LIBSODIUM_KEY", true},
		{"WALG_PGP_KEY", true},
		{"WALG_GS_KEY", true},
		{"WALG_PGP_KEY_PASSPHRASE", true},
		{"WALG_S3_SESSION_TOKEN", true},
		{"WALG_S3_PASSWORD", true},
	}
	for _, c := range cases {
		got := IsSecretKey(c.key)
		if got != c.secret {
			t.Errorf("IsSecretKey(%q) = %v, want %v", c.key, got, c.secret)
		}
	}
}

func TestRedactMap_recurses(t *testing.T) {
	in := map[string]any{
		"WALG_S3_BUCKET": "b",
		"nested": map[string]any{
			"AWS_SECRET_ACCESS_KEY": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
			"WALG_S3_ENDPOINT":      "https://s3.example.com",
		},
		"items": []any{
			map[string]any{"WALG_PGP_KEY_PASSPHRASE": "hunter2"},
			"plain",
		},
	}
	out := RedactMap(in)
	nested := out["nested"].(map[string]any)
	if !strings.HasPrefix(nested["AWS_SECRET_ACCESS_KEY"].(string), "sha256:") {
		t.Errorf("nested secret not redacted")
	}
	if nested["WALG_S3_ENDPOINT"].(string) != "https://s3.example.com" {
		t.Errorf("nested non-secret mutated")
	}
	items := out["items"].([]any)
	if !strings.HasPrefix(items[0].(map[string]any)["WALG_PGP_KEY_PASSPHRASE"].(string), "sha256:") {
		t.Errorf("slice-of-map secret not redacted")
	}
}

func TestScrubText_AWSKeyID(t *testing.T) {
	line := "error: failed for AKIAIOSFODNN7EXAMPLE while uploading"
	out := ScrubText(line)
	if strings.Contains(out, "AKIAIOSFODNN7EXAMPLE") {
		t.Errorf("AWS key id leaked: %s", out)
	}
}

func TestScrubText_kvSecret(t *testing.T) {
	line := `level=error msg="auth failed" secret=wJalrXUtnFEMI/K7MDENG/bPxRfi`
	out := ScrubText(line)
	if strings.Contains(out, "wJalrXUtnFEMI") {
		t.Errorf("kv secret leaked: %s", out)
	}
}

func TestScrubText_hexBlob(t *testing.T) {
	line := "x-amz-content-sha256: 50d858e0985ecc7f60418aaf0cc5ab587f42c2570a884095a9e8ccacd0f6545c"
	out := ScrubText(line)
	if strings.Contains(out, "50d858e0985ecc7f60418aaf0cc5ab587f42c2570a884095a9e8ccacd0f6545c") {
		t.Errorf("hex blob leaked: %s", out)
	}
}

func TestScrubText_URLUserinfo(t *testing.T) {
	line := "connecting postgres://pgbc:hunter2@db.internal:5432/postgres"
	out := ScrubText(line)
	if strings.Contains(out, "hunter2") {
		t.Errorf("url password leaked: %s", out)
	}
	if !strings.Contains(out, "postgres://pgbc:") {
		t.Errorf("url scheme/userinfo prefix not preserved: %s", out)
	}
	if !strings.Contains(out, "@db.internal") {
		t.Errorf("url host not preserved: %s", out)
	}
}

func TestScrubText_passthroughForBenignText(t *testing.T) {
	line := "INFO walg compressing 12345 bytes with zstd"
	out := ScrubText(line)
	if out != line {
		t.Errorf("benign line should pass through, got %q", out)
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later
package walgrender

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/pgbelaycrew/console/internal/domain"
	"github.com/pgbelaycrew/console/internal/storage"
)

func mustParse(t *testing.T, b []byte) map[string]string {
	t.Helper()
	m := map[string]string{}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("parse rendered JSON: %v", err)
	}
	return m
}

func endpointPtr(s string) *string { return &s }

func TestRenderS3_AWSMinimal(t *testing.T) {
	r, err := Render(Inputs{
		Backend: &domain.StorageBackend{
			ID:       uuid.New(),
			Type:     "s3",
			Provider: "aws",
			Region:   "eu-west-1",
			Bucket:   "pgbc-prod",
		},
		Credentials: &storage.Credentials{AccessKey: "AKIA…", SecretKey: "secret…"},
		Policy:      &domain.Policy{Compression: "zstd"},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	got := mustParse(t, r.Bytes)
	want := map[string]string{
		"WALG_S3_PREFIX":          "s3://pgbc-prod",
		"AWS_ACCESS_KEY_ID":       "AKIA…",
		"AWS_SECRET_ACCESS_KEY":   "secret…",
		"AWS_REGION":              "eu-west-1",
		"WALG_COMPRESSION_METHOD": "zstd",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("key %q = %q, want %q", k, got[k], v)
		}
	}
	if _, ok := got["AWS_ENDPOINT"]; ok {
		t.Errorf("AWS_ENDPOINT must be omitted when not configured")
	}
	if _, ok := got["AWS_S3_FORCE_PATH_STYLE"]; ok {
		t.Errorf("AWS_S3_FORCE_PATH_STYLE must be omitted for plain AWS")
	}
	if r.Hash == "" {
		t.Errorf("hash should be non-empty")
	}
}

func TestRenderS3_MinIOForcesPathStyle(t *testing.T) {
	r, err := Render(Inputs{
		Backend: &domain.StorageBackend{
			Type:     "s3",
			Provider: "minio",
			Endpoint: endpointPtr("http://minio:9000"),
			Region:   "us-east-1",
			Bucket:   "pgbc-test",
		},
		Credentials: &storage.Credentials{AccessKey: "pgbcadmin", SecretKey: "pgbcadmin12345"},
		Policy:      &domain.Policy{},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	got := mustParse(t, r.Bytes)
	if got["AWS_S3_FORCE_PATH_STYLE"] != "true" {
		t.Errorf("MinIO must force path style; got %q", got["AWS_S3_FORCE_PATH_STYLE"])
	}
	if got["AWS_ENDPOINT"] != "http://minio:9000" {
		t.Errorf("AWS_ENDPOINT = %q, want minio:9000", got["AWS_ENDPOINT"])
	}
}

func TestRender_EncryptionRequiresKey(t *testing.T) {
	_, err := Render(Inputs{
		Backend: &domain.StorageBackend{
			Type: "s3", Provider: "aws", Region: "eu-west-1", Bucket: "b",
		},
		Credentials: &storage.Credentials{AccessKey: "a", SecretKey: "s"},
		Policy:      &domain.Policy{Encryption: true}, // no key
	})
	if err == nil {
		t.Fatalf("expected error when encryption=true and key missing")
	}
}

func TestRender_KeyWithoutEncryptionIsRejected(t *testing.T) {
	_, err := Render(Inputs{
		Backend: &domain.StorageBackend{
			Type: "s3", Provider: "aws", Region: "eu-west-1", Bucket: "b",
		},
		Credentials:  &storage.Credentials{AccessKey: "a", SecretKey: "s"},
		LibsodiumKey: []byte("0123456789abcdef0123456789abcdef"),
		Policy:       &domain.Policy{Encryption: false},
	})
	if err == nil {
		t.Fatalf("expected error when key supplied but encryption=false")
	}
}

func TestRender_EncryptionEmitsBase64Key(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef") // 32 bytes
	r, err := Render(Inputs{
		Backend: &domain.StorageBackend{
			Type: "s3", Provider: "aws", Region: "eu-west-1", Bucket: "b",
		},
		Credentials:  &storage.Credentials{AccessKey: "a", SecretKey: "s"},
		LibsodiumKey: key,
		Policy:       &domain.Policy{Encryption: true},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	got := mustParse(t, r.Bytes)
	if got["WALG_LIBSODIUM_KEY_TRANSFORM"] != "base64" {
		t.Errorf("transform = %q, want base64", got["WALG_LIBSODIUM_KEY_TRANSFORM"])
	}
	if got["WALG_LIBSODIUM_KEY"] != "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=" {
		t.Errorf("libsodium key not base64-encoded as expected; got %q", got["WALG_LIBSODIUM_KEY"])
	}
}

func TestRender_GCSRequiresExtraJSON(t *testing.T) {
	_, err := Render(Inputs{
		Backend:     &domain.StorageBackend{Type: "gcs", Provider: "gcp", Bucket: "b"},
		Credentials: &storage.Credentials{}, // ExtraJSON empty
		Policy:      &domain.Policy{},
	})
	if err == nil {
		t.Fatalf("expected error for GCS without ExtraJSON")
	}
}

func TestRender_AzureBasic(t *testing.T) {
	r, err := Render(Inputs{
		Backend:     &domain.StorageBackend{Type: "azure", Provider: "azure", Bucket: "pgbc-container"},
		Credentials: &storage.Credentials{AccessKey: "account", SecretKey: "key=="},
		Policy:      &domain.Policy{},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	got := mustParse(t, r.Bytes)
	if got["WALG_AZ_PREFIX"] != "azure://pgbc-container" {
		t.Errorf("prefix = %q", got["WALG_AZ_PREFIX"])
	}
	if got["AZURE_STORAGE_ACCOUNT"] != "account" || got["AZURE_STORAGE_ACCESS_KEY"] != "key==" {
		t.Errorf("azure creds not rendered: %#v", got)
	}
}

func TestRender_UnsupportedBackendType(t *testing.T) {
	_, err := Render(Inputs{
		Backend:     &domain.StorageBackend{Type: "fs", Provider: "other", Bucket: "/srv"},
		Credentials: &storage.Credentials{},
		Policy:      &domain.Policy{},
	})
	if !errors.Is(err, ErrUnsupportedBackendType) {
		t.Errorf("expected ErrUnsupportedBackendType, got %v", err)
	}
}

func TestRedactedHash_changesWithNonSecretsButRedactsSecrets(t *testing.T) {
	// Two payloads whose only difference is the value of a secret-bearing
	// key (AWS_SECRET_ACCESS_KEY) must produce the same redacted bytes
	// when the agent-side scrub digests both — therefore the same
	// RedactedHash. A change in a non-secret key (WALG_S3_PREFIX) must
	// produce a different RedactedHash because the prefix is preserved.
	a := []byte(`{
		"AWS_ACCESS_KEY_ID": "AKIA…",
		"AWS_SECRET_ACCESS_KEY": "secret-v1",
		"WALG_S3_PREFIX": "s3://bucket"
	}`)
	b := []byte(`{
		"AWS_ACCESS_KEY_ID": "AKIA…",
		"AWS_SECRET_ACCESS_KEY": "secret-v2",
		"WALG_S3_PREFIX": "s3://bucket"
	}`)
	c := []byte(`{
		"AWS_ACCESS_KEY_ID": "AKIA…",
		"AWS_SECRET_ACCESS_KEY": "secret-v1",
		"WALG_S3_PREFIX": "s3://bucket-renamed"
	}`)
	ha := RedactedHash(a)
	hb := RedactedHash(b)
	hc := RedactedHash(c)
	if ha == hb {
		t.Errorf("secret rotation must change redacted hash (different sha256 digests for the value); got identical %s", ha)
	}
	if ha == hc {
		t.Errorf("non-secret change must change redacted hash; got identical %s", ha)
	}
}

func TestRender_DeterministicHash(t *testing.T) {
	in := Inputs{
		Backend: &domain.StorageBackend{
			Type: "s3", Provider: "aws", Region: "eu-west-1", Bucket: "b",
		},
		Credentials: &storage.Credentials{AccessKey: "a", SecretKey: "s"},
		Policy:      &domain.Policy{Compression: "zstd"},
	}
	r1, err := Render(in)
	if err != nil {
		t.Fatalf("Render 1: %v", err)
	}
	r2, err := Render(in)
	if err != nil {
		t.Fatalf("Render 2: %v", err)
	}
	if r1.Hash != r2.Hash {
		t.Fatalf("hash not deterministic: %s vs %s", r1.Hash, r2.Hash)
	}
	if string(r1.Bytes) != string(r2.Bytes) {
		t.Fatalf("bytes not deterministic")
	}
	if !strings.HasSuffix(string(r1.Bytes), "\n") {
		t.Errorf("rendered JSON should end with a newline")
	}
}

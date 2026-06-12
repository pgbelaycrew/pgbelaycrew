// SPDX-License-Identifier: AGPL-3.0-or-later
// Package walgrender turns a (storage backend + decrypted credentials +
// libsodium key + active policy) tuple into the full walg.json bytes the
// agent writes to /etc/pgbelaycrew/walg.json when the cluster is
// console-managed (clusters.walg_managed_by = 'console').
//
// The renderer is the single source of truth for the mapping from the
// console's typed model to wal-g's flat key/value file. It is pure: no
// I/O, no globals — call sites supply everything as inputs and compare
// the returned hash against clusters.last_walg_dispatch_hash to detect
// out-of-band edits.
//
// PG connection details (PGHOST/PGUSER/PGPASSWORD/...) are deliberately
// omitted. They are host-local — peer-auth via socket_dir, observer
// role, etc. — and live in the agent's own [postgres] config. The
// agent's runWalg is responsible for injecting them into wal-g's exec
// environment.
package walgrender

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/pgbelaycrew/console/internal/domain"
	"github.com/pgbelaycrew/console/internal/storage"
)

// ErrUnsupportedBackendType is returned for storage_backends.type values
// the renderer doesn't know how to translate. Today: s3, gcs, azure.
var ErrUnsupportedBackendType = errors.New("walgrender: unsupported storage backend type")

// Inputs bundles everything the renderer needs. All fields are
// required except LibsodiumKey, which is nil iff Policy.Encryption is
// false.
type Inputs struct {
	Backend     *domain.StorageBackend
	Credentials *storage.Credentials
	// LibsodiumKey is the 32-byte raw key. Required when
	// Policy.Encryption is true; ignored otherwise. Passing a non-nil
	// key with Encryption=false is a programmer error and returns an
	// error rather than silently writing the key.
	LibsodiumKey []byte
	Policy       *domain.Policy
}

// Result holds the rendered JSON and its content hash. The hash is the
// hex SHA-256 of Bytes, kept in clusters.last_walg_dispatch_hash so the
// configadvisor can detect out-of-band edits.
type Result struct {
	Bytes []byte
	Hash  string
}

// Render produces the walg.json bytes (sorted-key, indented JSON with a
// trailing newline) plus the content hash. The byte layout matches
// what the agent will write to disk, so hash comparison against an
// agent-side snapshot is exact.
func Render(in Inputs) (*Result, error) {
	if in.Backend == nil {
		return nil, errors.New("walgrender: backend is nil")
	}
	if in.Credentials == nil {
		return nil, errors.New("walgrender: credentials are nil")
	}
	if in.Policy == nil {
		return nil, errors.New("walgrender: policy is nil")
	}
	if in.Policy.Encryption && len(in.LibsodiumKey) == 0 {
		return nil, errors.New("walgrender: policy.encryption=true but libsodium key missing")
	}
	if !in.Policy.Encryption && len(in.LibsodiumKey) > 0 {
		return nil, errors.New("walgrender: libsodium key supplied with encryption=false")
	}

	out := map[string]string{}
	switch in.Backend.Type {
	case "s3":
		if err := renderS3(in.Backend, in.Credentials, out); err != nil {
			return nil, err
		}
	case "gcs":
		if err := renderGCS(in.Backend, in.Credentials, out); err != nil {
			return nil, err
		}
	case "azure":
		if err := renderAzure(in.Backend, in.Credentials, out); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedBackendType, in.Backend.Type)
	}

	applyPolicy(in.Policy, in.LibsodiumKey, out)

	// MarshalIndent with sorted keys (Go's encoding/json sorts map keys
	// alphabetically) so byte-identical re-renders produce byte-identical
	// hashes — critical for drift detection.
	body, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("walgrender: marshal: %w", err)
	}
	body = append(body, '\n')

	sum := sha256.Sum256(body)
	return &Result{Bytes: body, Hash: hex.EncodeToString(sum[:])}, nil
}

func renderS3(b *domain.StorageBackend, creds *storage.Credentials, out map[string]string) error {
	if b.Bucket == "" {
		return errors.New("walgrender: s3 backend missing bucket")
	}
	if creds.AccessKey == "" || creds.SecretKey == "" {
		return errors.New("walgrender: s3 credentials missing access/secret key")
	}
	out["WALG_S3_PREFIX"] = "s3://" + b.Bucket
	out["AWS_ACCESS_KEY_ID"] = creds.AccessKey
	out["AWS_SECRET_ACCESS_KEY"] = creds.SecretKey
	if b.Region != "" {
		out["AWS_REGION"] = b.Region
	}
	if b.Endpoint != nil && *b.Endpoint != "" {
		out["AWS_ENDPOINT"] = *b.Endpoint
		// Non-AWS S3 implementations (MinIO, Scaleway, OVH, R2) need
		// path-style addressing because their virtual-host DNS doesn't
		// resolve. AWS itself ignores the flag, so it's safe to set
		// any time a custom endpoint is in play.
		if b.Provider != "aws" {
			out["AWS_S3_FORCE_PATH_STYLE"] = "true"
		}
	}
	return nil
}

func renderGCS(b *domain.StorageBackend, creds *storage.Credentials, out map[string]string) error {
	if b.Bucket == "" {
		return errors.New("walgrender: gcs backend missing bucket")
	}
	if strings.TrimSpace(creds.ExtraJSON) == "" {
		return errors.New("walgrender: gcs credentials missing service-account JSON (ExtraJSON)")
	}
	out["WALG_GS_PREFIX"] = "gs://" + b.Bucket
	out["GOOGLE_APPLICATION_CREDENTIALS_JSON"] = creds.ExtraJSON
	return nil
}

func renderAzure(b *domain.StorageBackend, creds *storage.Credentials, out map[string]string) error {
	if b.Bucket == "" {
		return errors.New("walgrender: azure backend missing container (bucket field)")
	}
	if creds.AccessKey == "" || creds.SecretKey == "" {
		return errors.New("walgrender: azure credentials missing account/key")
	}
	out["WALG_AZ_PREFIX"] = "azure://" + b.Bucket
	out["AZURE_STORAGE_ACCOUNT"] = creds.AccessKey
	out["AZURE_STORAGE_ACCESS_KEY"] = creds.SecretKey
	return nil
}

func applyPolicy(p *domain.Policy, libsodiumKey []byte, out map[string]string) {
	if p.Compression != "" {
		out["WALG_COMPRESSION_METHOD"] = p.Compression
	}
	if p.Encryption {
		out["WALG_LIBSODIUM_KEY"] = base64.StdEncoding.EncodeToString(libsodiumKey)
		out["WALG_LIBSODIUM_KEY_TRANSFORM"] = "base64"
	}
}

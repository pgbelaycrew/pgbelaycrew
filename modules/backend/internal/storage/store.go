// SPDX-License-Identifier: AGPL-3.0-or-later
// Package storage manages the lifecycle of storage backends (S3/GCS/Azure)
// — CRUD, encrypted credential persistence, accessibility probes, and the
// 3-step rotation workflow described in the spec §11.10.
package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	pgbccrypto "github.com/pgbelaycrew/console/internal/crypto"
	"github.com/pgbelaycrew/console/internal/domain"
	"github.com/pgbelaycrew/console/internal/seal"
)

// Store wraps the storage_backends + storage_credentials tables. Master-
// key wrapping/unwrapping for the per-row DEKs goes through the seal
// manager, which fails the call with seal.ErrSealed when the system is
// not unsealed — that error bubbles up to the HTTP layer and the
// client receives a 503.
type Store struct {
	pool *pgxpool.Pool
	seal *seal.Manager
}

func NewStore(pool *pgxpool.Pool, sealMgr *seal.Manager) *Store {
	return &Store{pool: pool, seal: sealMgr}
}

var (
	ErrNotFound       = errors.New("storage backend not found")
	ErrInUse          = errors.New("storage backend referenced by clusters")
	ErrNoPrimary      = errors.New("no primary credential present")
	ErrNoLibsodiumKey = errors.New("no libsodium key configured for this storage backend")
	// ErrNoSecondary is returned when PromoteSecondary is called but no live
	// secondary credential exists. Without this guard the promotion would
	// revoke the primary and leave the backend with zero usable credentials.
	ErrNoSecondary = errors.New("no secondary credential to promote")
	// ErrSecondaryExists is returned when AddSecondary is called while a live
	// secondary already exists (enforced by idx_storage_credentials_secondary).
	ErrSecondaryExists = errors.New("a secondary credential already exists")
)

// LibsodiumKeySize is the wal-g / libsodium-secretstream key length.
// wal-g rejects keys of any other size at backup time.
const LibsodiumKeySize = 32

// LibsodiumKeyMeta is the metadata view of a configured libsodium key.
// The raw key material is never returned through this type — callers
// that need the bytes (the policy-apply dispatcher) use GetLibsodiumKey
// directly.
type LibsodiumKeyMeta struct {
	StorageBackendID uuid.UUID  `json:"storageBackendId"`
	Fingerprint      string     `json:"fingerprint"`
	CreatedAt        time.Time  `json:"createdAt"`
	CreatedBy        *uuid.UUID `json:"createdBy,omitempty"`
	RotatedAt        *time.Time `json:"rotatedAt,omitempty"`
}

// Credentials is the in-memory view of a S3-style key pair. Other backends
// (GCS service account JSON, Azure shared key) reuse the same struct with
// AccessKey ignored or repurposed.
type Credentials struct {
	AccessKey string
	SecretKey string
	// ExtraJSON holds provider-specific bytes (GCS SA JSON, Azure connection
	// string) that don't fit into AccessKey/SecretKey.
	ExtraJSON string
}

// CreateInput captures the attributes a user supplies when creating a backend.
type CreateInput struct {
	Name        string
	Type        string
	Provider    string
	Endpoint    *string
	Region      string
	Bucket      string
	Credentials Credentials
}

// Create inserts a new backend, encrypts the credentials, and returns the
// projection. Probing is the caller's responsibility (handler runs it
// synchronously and rolls back on failure).
// ErrInvalidEndpoint is returned when a backend endpoint/bucket fails
// validation at the store boundary.
var ErrInvalidEndpoint = errors.New("invalid storage endpoint")

// bucketNameRE constrains bucket names to the DNS-compatible S3 charset so a
// crafted bucket can't smuggle path traversal or URL metacharacters into the
// request line.
var bucketNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.\-]{1,61}[a-z0-9]$`)

// validateEndpoint rejects endpoints that could pivot SSRF or carry
// credentials in userinfo, and validates the bucket charset. Endpoint is
// optional (AWS-native backends have none); when present it must be an
// absolute http/https URL with a host and no embedded credentials.
func validateEndpoint(endpoint *string, bucket string) error {
	if endpoint != nil && *endpoint != "" {
		u, err := url.Parse(strings.TrimSpace(*endpoint))
		if err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidEndpoint, err)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return fmt.Errorf("%w: scheme must be http or https", ErrInvalidEndpoint)
		}
		if u.Host == "" || u.Hostname() == "" {
			return fmt.Errorf("%w: missing host", ErrInvalidEndpoint)
		}
		if u.User != nil {
			return fmt.Errorf("%w: credentials must not be embedded in the endpoint", ErrInvalidEndpoint)
		}
	}
	if bucket != "" && !bucketNameRE.MatchString(bucket) {
		return fmt.Errorf("%w: bucket name %q is not a valid S3 bucket", ErrInvalidEndpoint, bucket)
	}
	return nil
}

func (s *Store) Create(ctx context.Context, in CreateInput) (*domain.StorageBackend, error) {
	if err := validateEndpoint(in.Endpoint, in.Bucket); err != nil {
		return nil, err
	}
	id := uuid.New()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	const q = `
		INSERT INTO storage_backends (id, name, type, provider, endpoint, region, bucket)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`
	if _, err := tx.Exec(ctx, q, id, in.Name, in.Type, in.Provider, in.Endpoint, in.Region, in.Bucket); err != nil {
		return nil, err
	}
	if err := s.insertCredential(ctx, tx, id, "primary", in.Credentials); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// Get returns a backend by ID. clustersUsing is computed.
func (s *Store) Get(ctx context.Context, id uuid.UUID) (*domain.StorageBackend, error) {
	const q = `
		SELECT id, name, type, provider, endpoint, region, bucket, versioning, object_lock,
		       status, last_checked_at
		FROM storage_backends WHERE id = $1 AND deleted_at IS NULL
	`
	// Initialize the slice so JSON encodes `[]` instead of `null` when no
	// clusters reference this backend — the UI dereferences `.length`.
	b := &domain.StorageBackend{ClustersUsing: []uuid.UUID{}}
	if err := s.pool.QueryRow(ctx, q, id).Scan(
		&b.ID, &b.Name, &b.Type, &b.Provider, &b.Endpoint,
		&b.Region, &b.Bucket, &b.Versioning, &b.ObjectLock,
		&b.Status, &b.LastCheckedAt,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	const refs = `SELECT id FROM clusters WHERE storage_backend_id = $1 AND deleted_at IS NULL`
	rows, err := s.pool.Query(ctx, refs, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid uuid.UUID
		if err := rows.Scan(&cid); err != nil {
			return nil, err
		}
		b.ClustersUsing = append(b.ClustersUsing, cid)
	}
	return b, nil
}

// List returns all backends. Previously 1 + 2N queries (a Get per id, each
// of which ran a second clusters query); now a single query with a correlated
// array_agg of the referencing clusters (WP10).
func (s *Store) List(ctx context.Context) ([]domain.StorageBackend, error) {
	const q = `
		SELECT sb.id, sb.name, sb.type, sb.provider, sb.endpoint, sb.region, sb.bucket,
		       sb.versioning, sb.object_lock, sb.status, sb.last_checked_at,
		       COALESCE(
		         (SELECT array_agg(c.id)
		          FROM clusters c
		          WHERE c.storage_backend_id = sb.id AND c.deleted_at IS NULL),
		         '{}'
		       ) AS clusters_using
		FROM storage_backends sb
		WHERE sb.deleted_at IS NULL
		ORDER BY sb.created_at DESC
	`
	rows, err := s.pool.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.StorageBackend{}
	for rows.Next() {
		b := domain.StorageBackend{ClustersUsing: []uuid.UUID{}}
		if err := rows.Scan(
			&b.ID, &b.Name, &b.Type, &b.Provider, &b.Endpoint,
			&b.Region, &b.Bucket, &b.Versioning, &b.ObjectLock,
			&b.Status, &b.LastCheckedAt, &b.ClustersUsing,
		); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// Update applies a non-credential patch.
func (s *Store) Update(ctx context.Context, id uuid.UUID, name, endpoint, region, bucket *string) (*domain.StorageBackend, error) {
	b := ""
	if bucket != nil {
		b = *bucket
	}
	if err := validateEndpoint(endpoint, b); err != nil {
		return nil, err
	}
	const q = `
		UPDATE storage_backends SET
			name = COALESCE($2, name),
			endpoint = COALESCE($3, endpoint),
			region = COALESCE($4, region),
			bucket = COALESCE($5, bucket)
		WHERE id = $1 AND deleted_at IS NULL
	`
	tag, err := s.pool.Exec(ctx, q, id, name, endpoint, region, bucket)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	return s.Get(ctx, id)
}

// Delete soft-deletes the backend, refusing if any cluster still references it.
func (s *Store) Delete(ctx context.Context, id uuid.UUID) error {
	var count int
	if err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM clusters WHERE storage_backend_id = $1 AND deleted_at IS NULL`, id,
	).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return fmt.Errorf("%w: %d cluster(s) reference this backend", ErrInUse, count)
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE storage_backends SET deleted_at = now() WHERE id = $1 AND deleted_at IS NULL`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// PrimaryCredentials returns the decrypted primary credentials. Used at the
// boundary where we hand them to a driver or push them down a gRPC stream.
func (s *Store) PrimaryCredentials(ctx context.Context, backendID uuid.UUID) (*Credentials, error) {
	return s.credentialsByRole(ctx, backendID, "primary")
}

func (s *Store) credentialsByRole(ctx context.Context, backendID uuid.UUID, role string) (*Credentials, error) {
	const q = `
		SELECT encrypted_blob, dek_wrapped FROM storage_credentials
		WHERE storage_backend_id = $1 AND role = $2 AND revoked_at IS NULL
	`
	var enc, dekWrapped []byte
	if err := s.pool.QueryRow(ctx, q, backendID, role).Scan(&enc, &dekWrapped); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNoPrimary
		}
		return nil, err
	}
	dek, err := s.seal.Decrypt(dekWrapped)
	if err != nil {
		return nil, fmt.Errorf("unwrap DEK: %w", err)
	}
	plaintext, err := pgbccrypto.Decrypt(dek, enc)
	if err != nil {
		return nil, fmt.Errorf("decrypt creds: %w", err)
	}
	// Layout: accessKey + 0x01 + secretKey + 0x01 + extraJSON
	creds := decode(plaintext)
	return creds, nil
}

// AddSecondary starts the rotation flow: stores a new credential set in the
// `secondary` role. Subsequent backups try the new keys first and fall back
// to the primary if the agent rejects. At most one live secondary may exist
// per backend (idx_storage_credentials_secondary); a second concurrent or
// repeated AddSecondary is rejected with ErrSecondaryExists rather than
// silently stacking rows that PromoteSecondary could not disambiguate (#9).
func (s *Store) AddSecondary(ctx context.Context, backendID uuid.UUID, in Credentials) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := s.insertCredential(ctx, tx, backendID, "secondary", in); err != nil {
		if isUniqueViolation(err) {
			return ErrSecondaryExists
		}
		return err
	}
	return tx.Commit(ctx)
}

// PromoteSecondary swaps the live secondary into the primary slot. It first
// locks and counts the live secondary rows and requires exactly one: a
// promote with no secondary used to revoke the primary anyway (a 0-row UPDATE
// is not an error), leaving the backend with no usable credentials until
// manual surgery (#9). The promotion targets that specific row id so the
// just-promoted credential is never caught by the primary-revoke step.
func (s *Store) PromoteSecondary(ctx context.Context, backendID uuid.UUID) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// Lock the live secondary row(s) for the duration of the transaction and
	// require exactly one. The partial unique index keeps this at 0 or 1 in
	// practice; >1 is treated as a conflict rather than silently promoting an
	// arbitrary row.
	rows, err := tx.Query(ctx,
		`SELECT id FROM storage_credentials
		   WHERE storage_backend_id = $1 AND role = 'secondary' AND revoked_at IS NULL
		   FOR UPDATE`,
		backendID,
	)
	if err != nil {
		return err
	}
	var secondaryIDs []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		secondaryIDs = append(secondaryIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	switch len(secondaryIDs) {
	case 1:
		// ok
	case 0:
		return ErrNoSecondary
	default:
		// Should be unreachable once idx_storage_credentials_secondary exists.
		return ErrSecondaryExists
	}

	// Revoke the current primary, then promote the specific secondary row.
	if _, err := tx.Exec(ctx,
		`UPDATE storage_credentials SET role = 'revoked', revoked_at = now() WHERE storage_backend_id = $1 AND role = 'primary'`,
		backendID,
	); err != nil {
		return err
	}
	ct, err := tx.Exec(ctx,
		`UPDATE storage_credentials SET role = 'primary', promoted_at = now() WHERE id = $1`,
		secondaryIDs[0],
	)
	if err != nil {
		return err
	}
	if ct.RowsAffected() != 1 {
		// The locked row vanished under us — abort rather than commit a
		// backend with a revoked primary and no replacement.
		return ErrNoSecondary
	}
	return tx.Commit(ctx)
}

// isUniqueViolation reports whether err is a Postgres unique-violation
// (SQLSTATE 23505), detected via the typed *pgconn.PgError code.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// revokedCredentialGrace is how long a revoked credential row is retained
// before RevokeOld is allowed to delete it. Keeping the row for a grace
// window lets an in-flight transfer that was started under the old credential
// finish, and preserves an audit trail of the rotation. Previously RevokeOld
// deleted every revoked row immediately, ignoring its documented retention
// intent (H13).
const revokedCredentialGrace = 24 * time.Hour

// RevokeOld deletes revoked credential rows whose revoked_at is older than
// revokedCredentialGrace, leaving recently-revoked rows in place during the
// grace window.
func (s *Store) RevokeOld(ctx context.Context, backendID uuid.UUID) error {
	cutoff := time.Now().UTC().Add(-revokedCredentialGrace)
	_, err := s.pool.Exec(ctx,
		`DELETE FROM storage_credentials
		   WHERE storage_backend_id = $1 AND role = 'revoked'
		     AND revoked_at IS NOT NULL AND revoked_at < $2`, backendID, cutoff)
	return err
}

// RecordProbe writes a row to storage_probes and updates the cached status.
func (s *Store) RecordProbe(ctx context.Context, backendID uuid.UUID, status string, latencyMs int, errMsg string, versioning, objectLock bool) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	const ins = `
		INSERT INTO storage_probes (storage_backend_id, status, latency_ms, error_message, versioning, object_lock)
		VALUES ($1, $2, $3, NULLIF($4,''), $5, $6)
	`
	if _, err := tx.Exec(ctx, ins, backendID, status, latencyMs, errMsg, versioning, objectLock); err != nil {
		return err
	}
	const upd = `
		UPDATE storage_backends SET status = $2::storage_status_kind, last_checked_at = now(),
			last_check_error = NULLIF($3, ''), versioning = $4, object_lock = $5
		WHERE id = $1
	`
	if _, err := tx.Exec(ctx, upd, backendID, status, errMsg, versioning, objectLock); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// UsageRow is the per-backend aggregate the UI surfaces in the storage list.
type UsageRow struct {
	BackendID   uuid.UUID
	Bytes       int64
	ObjectCount int64
	NewestAt    *time.Time
}

// Usage rolls up backup_runs by storage_backend: sum(size_bytes) for the
// dashboard's per-backend usage chip, count(*) as a proxy for "objects in
// the bucket" (each backup run lands as a wal-g manifest + tar set, so
// the row count is a stable lower bound), and the most recent
// completed_at as a freshness anchor. Soft-deleted runs are excluded so
// the number tracks live data only.
func (s *Store) Usage(ctx context.Context) ([]UsageRow, error) {
	const q = `
		SELECT br.storage_backend_id,
		       COALESCE(SUM(br.size_bytes), 0)::bigint AS bytes,
		       COUNT(*)::bigint AS object_count,
		       MAX(br.completed_at) AS newest_at
		  FROM backup_runs br
		 WHERE br.storage_backend_id IS NOT NULL
		   AND br.deleted_at IS NULL
		   AND br.status = 'success'
		 GROUP BY br.storage_backend_id
	`
	rows, err := s.pool.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UsageRow{}
	for rows.Next() {
		var r UsageRow
		if err := rows.Scan(&r.BackendID, &r.Bytes, &r.ObjectCount, &r.NewestAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// IDsActive returns every active backend ID (used by the cron probe worker).
func (s *Store) IDsActive(ctx context.Context) ([]uuid.UUID, error) {
	rows, err := s.pool.Query(ctx, `SELECT id FROM storage_backends WHERE deleted_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, nil
}

// insertCredential is the common path used by Create and AddSecondary.
func (s *Store) insertCredential(ctx context.Context, tx pgx.Tx, backendID uuid.UUID, role string, c Credentials) error {
	dek, err := pgbccrypto.NewDEK()
	if err != nil {
		return err
	}
	plaintext := encode(c)
	encrypted, err := pgbccrypto.Encrypt(dek, plaintext)
	if err != nil {
		return err
	}
	wrappedDEK, err := s.seal.Encrypt(dek)
	if err != nil {
		return err
	}
	fp := pgbccrypto.Hash(plaintext)
	const q = `
		INSERT INTO storage_credentials (storage_backend_id, role, encrypted_blob, dek_wrapped, fingerprint)
		VALUES ($1, $2, $3, $4, $5)
	`
	_, err = tx.Exec(ctx, q, backendID, role, encrypted, wrappedDEK, hex.EncodeToString(fp[:]))
	return err
}

// credEnvelopeMagic prefixes the JSON-framed credential plaintext. The
// legacy 0x01-delimited format is ASCII and never begins with a NUL, so the
// leading 0x00 unambiguously distinguishes new rows from old ones (H14).
var credEnvelopeMagic = []byte{0x00, 'C', 'R', '1'}

// encode serializes a Credentials value as `magic || json(c)`. The old
// format split on 0x01, which corrupted parsing when ExtraJSON (GCS/Azure
// arbitrary bytes) contained a 0x01; JSON framing has no such ambiguity.
func encode(c Credentials) []byte {
	body, err := json.Marshal(credEnvelope(c)) //nolint:gosec // G117: plaintext input to envelope encryption (saveCredentials encrypts before persisting), never stored raw
	if err != nil {
		// json.Marshal of a struct of strings cannot fail; fall back to the
		// legacy delimiter form rather than panicking.
		return legacyEncode(c)
	}
	return append(append([]byte{}, credEnvelopeMagic...), body...)
}

type credEnvelope struct {
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
	ExtraJSON string `json:"extra_json"`
}

// decode parses both the new JSON-framed format and the legacy
// 0x01-delimited format (detected by the absence of the magic prefix) so
// rows written before this change keep decoding.
func decode(b []byte) *Credentials {
	if len(b) >= len(credEnvelopeMagic) && bytes.Equal(b[:len(credEnvelopeMagic)], credEnvelopeMagic) {
		var env credEnvelope
		if err := json.Unmarshal(b[len(credEnvelopeMagic):], &env); err != nil {
			return &Credentials{}
		}
		return &Credentials{AccessKey: env.AccessKey, SecretKey: env.SecretKey, ExtraJSON: env.ExtraJSON}
	}
	return legacyDecode(b)
}

// legacyEncode/legacyDecode preserve the original 0x01-delimited layout for
// backward-compatible reads of rows written before H14.
func legacyEncode(c Credentials) []byte {
	out := []byte(c.AccessKey)
	out = append(out, 0x01)
	out = append(out, c.SecretKey...)
	out = append(out, 0x01)
	out = append(out, c.ExtraJSON...)
	return out
}

func legacyDecode(b []byte) *Credentials {
	c := &Credentials{}
	idx1 := bytesIndex(b, 0x01)
	if idx1 < 0 {
		c.AccessKey = string(b)
		return c
	}
	c.AccessKey = string(b[:idx1])
	rest := b[idx1+1:]
	idx2 := bytesIndex(rest, 0x01)
	if idx2 < 0 {
		c.SecretKey = string(rest)
		return c
	}
	c.SecretKey = string(rest[:idx2])
	c.ExtraJSON = string(rest[idx2+1:])
	return c
}

func bytesIndex(b []byte, sep byte) int {
	for i, x := range b {
		if x == sep {
			return i
		}
	}
	return -1
}

// GenerateLibsodiumKey returns 32 fresh random bytes suitable for use as
// a wal-g libsodium-secretstream key. Same envelope-via-base64 wrapper
// is applied on the wire by SetLibsodiumKey's callers.
func GenerateLibsodiumKey() ([]byte, error) {
	buf := make([]byte, LibsodiumKeySize)
	if _, err := rand.Read(buf); err != nil {
		return nil, fmt.Errorf("read random bytes: %w", err)
	}
	return buf, nil
}

// SetLibsodiumKey stores (or replaces) the libsodium key for a storage
// backend. The key is sealed under a fresh DEK that is itself wrapped by
// the master key — same envelope as storage_credentials.
//
// Replacing the key marks the existing row's rotated_at and overwrites
// the encrypted material. Operators MUST keep an off-band copy of the
// old key if they need to restore from backups taken before the
// rotation; this method does not re-encrypt past backups.
func (s *Store) SetLibsodiumKey(ctx context.Context, backendID uuid.UUID, key []byte, byUserID uuid.UUID) (*LibsodiumKeyMeta, error) {
	if len(key) != LibsodiumKeySize {
		return nil, fmt.Errorf("libsodium key must be exactly %d bytes (got %d)", LibsodiumKeySize, len(key))
	}
	dek, err := pgbccrypto.NewDEK()
	if err != nil {
		return nil, err
	}
	encrypted, err := pgbccrypto.Encrypt(dek, key)
	if err != nil {
		return nil, err
	}
	wrappedDEK, err := s.seal.Encrypt(dek)
	if err != nil {
		return nil, err
	}
	fp := pgbccrypto.Hash(key)
	fpHex := hex.EncodeToString(fp[:])
	var (
		createdAt time.Time
		createdBy *uuid.UUID
		rotatedAt *time.Time
	)
	const upsert = `
		INSERT INTO storage_libsodium_keys (
			storage_backend_id, encrypted_blob, dek_wrapped, fingerprint, created_by
		) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (storage_backend_id) DO UPDATE
		SET encrypted_blob = EXCLUDED.encrypted_blob,
		    dek_wrapped    = EXCLUDED.dek_wrapped,
		    fingerprint    = EXCLUDED.fingerprint,
		    created_by     = EXCLUDED.created_by,
		    rotated_at     = now()
		RETURNING created_at, created_by, rotated_at
	`
	var byArg any = byUserID
	if byUserID == uuid.Nil {
		byArg = nil
	}
	if err := s.pool.QueryRow(ctx, upsert, backendID, encrypted, wrappedDEK, fpHex, byArg).
		Scan(&createdAt, &createdBy, &rotatedAt); err != nil {
		return nil, err
	}
	return &LibsodiumKeyMeta{
		StorageBackendID: backendID,
		Fingerprint:      fpHex,
		CreatedAt:        createdAt,
		CreatedBy:        createdBy,
		RotatedAt:        rotatedAt,
	}, nil
}

// GetLibsodiumKey returns the plaintext libsodium key for a storage
// backend. Used by the policy-apply dispatcher to include the key in
// the wal-g env push when the policy's `encryption` flag is on.
// Returns ErrNoLibsodiumKey when the backend has no key configured.
func (s *Store) GetLibsodiumKey(ctx context.Context, backendID uuid.UUID) ([]byte, error) {
	const q = `
		SELECT encrypted_blob, dek_wrapped
		FROM storage_libsodium_keys
		WHERE storage_backend_id = $1
	`
	var enc, dekWrapped []byte
	if err := s.pool.QueryRow(ctx, q, backendID).Scan(&enc, &dekWrapped); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNoLibsodiumKey
		}
		return nil, err
	}
	dek, err := s.seal.Decrypt(dekWrapped)
	if err != nil {
		return nil, fmt.Errorf("unwrap DEK: %w", err)
	}
	plaintext, err := pgbccrypto.Decrypt(dek, enc)
	if err != nil {
		return nil, fmt.Errorf("decrypt libsodium key: %w", err)
	}
	return plaintext, nil
}

// LibsodiumKeyMeta returns the metadata for a configured libsodium key
// (fingerprint, timestamps) without decrypting the key material. Safe
// to call when the master key is sealed.
func (s *Store) LibsodiumKeyMetadata(ctx context.Context, backendID uuid.UUID) (*LibsodiumKeyMeta, error) {
	const q = `
		SELECT fingerprint, created_at, created_by, rotated_at
		FROM storage_libsodium_keys
		WHERE storage_backend_id = $1
	`
	out := &LibsodiumKeyMeta{StorageBackendID: backendID}
	if err := s.pool.QueryRow(ctx, q, backendID).
		Scan(&out.Fingerprint, &out.CreatedAt, &out.CreatedBy, &out.RotatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNoLibsodiumKey
		}
		return nil, err
	}
	return out, nil
}

// ErrNoKey lets the backups package detect "no key configured"
// without importing this package — it accepts an interface and calls
// errors.Is against this value. Satisfies the LibsodiumLookup contract.
func (s *Store) ErrNoKey() error { return ErrNoLibsodiumKey }

// DeleteLibsodiumKey removes the libsodium key for a storage backend.
// Subsequent policy-apply pushes won't include the key; if a policy
// still has encryption=true, the agent will fail to encrypt backups
// at wal-g invocation time. Returns ErrNoLibsodiumKey when no key was
// configured.
func (s *Store) DeleteLibsodiumKey(ctx context.Context, backendID uuid.UUID) error {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM storage_libsodium_keys WHERE storage_backend_id = $1`,
		backendID,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNoLibsodiumKey
	}
	return nil
}

// SPDX-License-Identifier: AGPL-3.0-or-later
package seal

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/audit"
	pgbccrypto "github.com/pgbelaycrew/console/internal/crypto"
)

// State is the seal state machine.
type State string

const (
	// StateUninitialized — the master_keys table is empty. The first
	// authenticated admin completes Init through the UI to choose a
	// password and generate the master key.
	StateUninitialized State = "uninitialized"
	// StateSealed — master_keys has rows but no key bytes are loaded.
	// The operator submits the password to /api/v1/seal/unseal.
	StateSealed State = "sealed"
	// StateUnsealed — master keys are unwrapped in memory; Encrypt and
	// Decrypt work normally.
	StateUnsealed State = "unsealed"
)

// ErrSealed is returned by Encrypt / Decrypt when no active key is in memory.
var ErrSealed = errors.New("master key sealed; submit unseal password through /api/v1/seal/unseal")

// UnsealHook is a callback registered through OnUnseal. It runs (in a
// goroutine) every time the system transitions to StateUnsealed —
// either via Init on a fresh boot or via Unseal after a restart.
// Subsystems that need the master key (PKI CA load, signing key load,
// agent gRPC plane) register here so their bring-up follows the
// operator's password submission instead of forcing a process
// restart.
type UnsealHook func(ctx context.Context) error

// Manager owns the sealed/unsealed lifecycle of the master key. There
// is exactly one Manager per process; it is concurrency-safe. Encrypt
// and Decrypt block briefly on a read lock; Init / Unseal / Seal take
// the write lock and are expected to be rare.
type Manager struct {
	pool   *pgxpool.Pool
	logger *slog.Logger
	audit  *audit.Logger

	mu            sync.RWMutex
	state         State
	keys          map[uint8][]byte // version → 32-byte plaintext master key
	activeVersion uint8
	hooks         []UnsealHook
}

// NewManager inspects the master_keys table and decides initial state:
//   - any non-purged row → StateSealed
//   - empty table        → StateUninitialized
//
// There is no env-fallback: the master key only ever exists either
// inside an unsealed Manager or inside a master_keys.wrapped_key row
// protected by a password-derived KEK.
func NewManager(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger, auditLog *audit.Logger) (*Manager, error) {
	m := &Manager{
		pool:   pool,
		logger: logger,
		audit:  auditLog,
		keys:   map[uint8][]byte{},
	}

	var count int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM master_keys WHERE status != 'purged'`).Scan(&count); err != nil {
		return nil, fmt.Errorf("count master_keys: %w", err)
	}

	if count > 0 {
		m.state = StateSealed
	} else {
		m.state = StateUninitialized
	}
	return m, nil
}

// State returns the current seal state.
func (m *Manager) State() State {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.state
}

// Stats is the non-secret view used by the /api/v1/seal/status endpoint.
type Stats struct {
	State             State   `json:"state"`
	ActiveVersion     uint8   `json:"activeVersion,omitempty"`
	UnwrappedVersions []uint8 `json:"unwrappedVersions,omitempty"`
}

// Stats returns the current state without exposing key material.
func (m *Manager) Stats() Stats {
	m.mu.RLock()
	defer m.mu.RUnlock()
	versions := make([]uint8, 0, len(m.keys))
	for v := range m.keys {
		versions = append(versions, v)
	}
	return Stats{State: m.state, ActiveVersion: m.activeVersion, UnwrappedVersions: versions}
}

// Encrypt seals plaintext under the active master key, stamping the
// versioned envelope header. Fails with ErrSealed when no key is loaded.
func (m *Manager) Encrypt(plaintext []byte) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.activeVersion == 0 {
		return nil, ErrSealed
	}
	key, ok := m.keys[m.activeVersion]
	if !ok {
		return nil, ErrSealed
	}
	return pgbccrypto.EncryptV(m.activeVersion, key, plaintext)
}

// EncryptForVersion is used by the rotation worker to re-wrap a blob
// under a specific (typically the new) master key version.
func (m *Manager) EncryptForVersion(version uint8, plaintext []byte) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	key, ok := m.keys[version]
	if !ok {
		return nil, fmt.Errorf("master key v%d not loaded", version)
	}
	return pgbccrypto.EncryptV(version, key, plaintext)
}

// Decrypt opens a versioned envelope. The envelope header names the
// master-key-version that produced the wrapping; we look it up in the
// in-memory map and AES-GCM-open. There is no legacy fallback —
// every blob in this codebase was written through Encrypt/EncryptV
// since migration 0027 wiped any pre-existing data.
func (m *Manager) Decrypt(blob []byte) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.activeVersion == 0 {
		return nil, ErrSealed
	}
	v, ok := pgbccrypto.EnvelopeKeyVersion(blob)
	if !ok {
		return nil, errors.New("blob is not in versioned envelope format")
	}
	key, exists := m.keys[v]
	if !exists {
		return nil, fmt.Errorf("master key v%d not loaded", v)
	}
	return pgbccrypto.DecryptV(func(uint8) ([]byte, error) { return key, nil }, blob)
}

// Init handles first-boot initialisation. Valid only when state is
// StateUninitialized. Generates a fresh 32-byte master key, wraps it
// under a password-derived KEK (Argon2id with fresh salt), and
// inserts it as version 1 with status 'active'. End state: Unsealed.
func (m *Manager) Init(ctx context.Context, password, createdBy string) error {
	if password == "" {
		return errors.New("password is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.state != StateUninitialized {
		return errors.New("already initialised")
	}

	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return err
	}

	params, err := DefaultArgon2idParams()
	if err != nil {
		return err
	}
	kek, err := DeriveKEK(password, params)
	if err != nil {
		return err
	}
	defer Zero(kek)

	wrapped, err := pgbccrypto.Encrypt(kek, key)
	if err != nil {
		return fmt.Errorf("wrap master key: %w", err)
	}
	paramsJSON, err := json.Marshal(params)
	if err != nil {
		return err
	}

	var createdByArg any
	if createdBy != "" {
		createdByArg = createdBy
	}
	const insert = `
		INSERT INTO master_keys (version, wrapped_key, kdf_alg, kdf_params, status, created_by, reason)
		VALUES (1, $1, 'argon2id', $2::jsonb, 'active', $3, 'first-boot init')
	`
	if _, err := m.pool.Exec(ctx, insert, wrapped, paramsJSON, createdByArg); err != nil {
		return fmt.Errorf("insert master_keys: %w", err)
	}

	m.keys[1] = key
	m.activeVersion = 1
	m.state = StateUnsealed

	if m.audit != nil {
		if err := m.audit.Append(ctx, audit.Entry{
			Actor:        createdBy,
			Action:       "master_key.init",
			ResourceType: "master_key",
			Status:       "info",
			Details:      map[string]any{"version": 1},
		}); err != nil && m.logger != nil {
			m.logger.Error("seal: audit append failed", "action", "master_key.init", "err", err)
		}
	}
	m.fireHooks()
	return nil
}

// Unseal loads every non-purged master_keys row and unwraps each via
// the password-derived KEK. Each row carries its own kdf_params (in
// particular the Argon2id salt), so a single password can decrypt
// many versions written at different times.
func (m *Manager) Unseal(ctx context.Context, password string) error {
	if password == "" {
		return errors.New("password is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.state == StateUnsealed && m.activeVersion > 0 && len(m.keys) > 0 {
		return errors.New("already unsealed")
	}

	rows, err := m.pool.Query(ctx, `
		SELECT version, wrapped_key, kdf_params, status
		FROM master_keys WHERE status != 'purged' ORDER BY version
	`)
	if err != nil {
		return err
	}
	defer rows.Close()

	keys := map[uint8][]byte{}
	var activeVer uint8
	for rows.Next() {
		var version int
		var wrapped, paramsBytes []byte
		var status string
		if err := rows.Scan(&version, &wrapped, &paramsBytes, &status); err != nil {
			return err
		}
		var params Argon2idParams
		if err := json.Unmarshal(paramsBytes, &params); err != nil {
			return fmt.Errorf("parse kdf_params for v%d: %w", version, err)
		}
		kek, err := DeriveKEK(password, params)
		if err != nil {
			return fmt.Errorf("derive KEK for v%d: %w", version, err)
		}
		plaintext, decryptErr := pgbccrypto.Decrypt(kek, wrapped)
		Zero(kek)
		if decryptErr != nil {
			for _, k := range keys {
				Zero(k)
			}
			return errors.New("invalid unseal password")
		}
		if len(plaintext) != 32 {
			Zero(plaintext)
			return fmt.Errorf("master key v%d wrong length %d", version, len(plaintext))
		}
		if version < 0 || version > math.MaxUint8 {
			Zero(plaintext)
			return fmt.Errorf("master key version %d out of uint8 range", version)
		}
		keys[uint8(version)] = plaintext
		if status == "active" {
			activeVer = uint8(version)
		}
	}
	if err := rows.Err(); err != nil {
		for _, k := range keys {
			Zero(k)
		}
		return err
	}
	if len(keys) == 0 {
		return errors.New("no master keys to unseal")
	}
	if activeVer == 0 {
		for _, k := range keys {
			Zero(k)
		}
		return errors.New("no active master key — DB is in inconsistent state")
	}

	for _, k := range m.keys {
		Zero(k)
	}
	m.keys = keys
	m.activeVersion = activeVer
	m.state = StateUnsealed

	if m.audit != nil {
		if err := m.audit.Append(ctx, audit.Entry{
			Action:       "master_key.unseal",
			ResourceType: "master_key",
			Status:       "info",
			Details:      map[string]any{"versions_loaded": len(keys), "active_version": activeVer},
		}); err != nil && m.logger != nil {
			m.logger.Error("seal: audit append failed", "action", "master_key.unseal", "err", err)
		}
	}
	m.fireHooks()
	return nil
}

// Seal zeroes all in-memory master keys and resets to Sealed state.
// Subsequent Encrypt/Decrypt calls fail until Unseal is called again.
func (m *Manager) Seal() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range m.keys {
		Zero(k)
	}
	m.keys = map[uint8][]byte{}
	m.activeVersion = 0
	if m.state == StateUnsealed {
		m.state = StateSealed
	}
	if m.audit != nil {
		if err := m.audit.Append(context.Background(), audit.Entry{
			Action:       "master_key.seal",
			ResourceType: "master_key",
			Status:       "info",
		}); err != nil && m.logger != nil {
			m.logger.Error("seal: audit append failed", "action", "master_key.seal", "err", err)
		}
	}
}

// VersionInfo is the non-secret projection of a master_keys row.
type VersionInfo struct {
	Version   uint8      `json:"version"`
	Status    string     `json:"status"`
	CreatedAt time.Time  `json:"createdAt"`
	CreatedBy string     `json:"createdBy,omitempty"`
	RetiredAt *time.Time `json:"retiredAt,omitempty"`
	PurgedAt  *time.Time `json:"purgedAt,omitempty"`
	Reason    string     `json:"reason,omitempty"`
}

// Versions returns every master_keys row (including purged) for the
// UI's security history view.
func (m *Manager) Versions(ctx context.Context) ([]VersionInfo, error) {
	rows, err := m.pool.Query(ctx, `
		SELECT version, status, created_at, COALESCE(created_by, ''),
		       retired_at, purged_at, COALESCE(reason, '')
		FROM master_keys ORDER BY version
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []VersionInfo{}
	for rows.Next() {
		var vi VersionInfo
		var version int
		if err := rows.Scan(&version, &vi.Status, &vi.CreatedAt, &vi.CreatedBy, &vi.RetiredAt, &vi.PurgedAt, &vi.Reason); err != nil {
			return nil, err
		}
		if version < 0 || version > math.MaxUint8 {
			return nil, fmt.Errorf("master key version %d out of uint8 range", version)
		}
		vi.Version = uint8(version)
		out = append(out, vi)
	}
	return out, rows.Err()
}

// ActiveVersion returns the currently active master-key version, or
// zero if no key is loaded. Used by the rotation worker.
func (m *Manager) ActiveVersion() uint8 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.activeVersion
}

// OnUnseal registers a callback that fires every time the system
// reaches StateUnsealed. If the system is already unsealed when this
// is called (late registrant), the callback fires immediately in a
// goroutine. Errors are logged through the manager's logger but do
// not roll back the unseal.
func (m *Manager) OnUnseal(cb UnsealHook) {
	m.mu.Lock()
	m.hooks = append(m.hooks, cb)
	alreadyUnsealed := m.state == StateUnsealed && m.activeVersion > 0
	m.mu.Unlock()
	if alreadyUnsealed {
		go m.runHook(cb)
	}
}

// fireHooks runs every registered callback in its own goroutine.
// Caller must hold m.mu so it sees a consistent hook list.
func (m *Manager) fireHooks() {
	for _, h := range m.hooks {
		go m.runHook(h)
	}
}

func (m *Manager) runHook(h UnsealHook) {
	if err := h(context.Background()); err != nil && m.logger != nil {
		m.logger.Error("seal: unseal hook failed", "err", err)
	}
}

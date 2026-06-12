// SPDX-License-Identifier: AGPL-3.0-or-later
// Package approvals implements the single-approval engine. Destructive
// operations (cluster deletion, restore-cluster real, emergency restore,
// manual backup deletion, PKI/master-key rotation, …) create an
// approval_request row with required_count = 1. One other actor calls
// Decide; the requester can never approve their own request, so a single
// approval always represents two distinct humans (requester + approver).
// Once the approve count reaches required_count the registered callback fires.
package approvals

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Engine is process-wide. Callbacks are registered by resource_type at boot.
type Engine struct {
	pool      *pgxpool.Pool
	mu        sync.RWMutex
	callbacks map[string]Callback
	logger    *slog.Logger
	// errorObserver receives every callback error alongside the
	// approval Request, after the engine logs it. The main wires this
	// to the audit logger so a "callback granted but side-effect
	// failed" event is not silently dropped — that scenario was
	// previously hidden behind `_ = cb(...)` and could leave the
	// system in an inconsistent state (e.g. cluster.delete approved
	// in the DB but agent certs not revoked because of a transient
	// failure).
	errorObserver ErrorObserver
}

// ErrorObserver is invoked whenever a granted-approval callback
// returns an error. Implementations should be cheap and non-blocking:
// the engine runs them inline after the transaction commits.
type ErrorObserver func(ctx context.Context, req Request, err error)

// Callback fires when an approval request transitions to `granted`. The hook
// runs in a fresh DB transaction owned by the caller; do all side-effects
// idempotently — the engine will not retry if the callback returns an error.
type Callback func(ctx context.Context, req Request) error

// Request is the public projection of an approval row.
type Request struct {
	ID            uuid.UUID
	ResourceType  string
	ResourceID    uuid.UUID
	RequiredCount int
	CurrentCount  int
	RequestedBy   uuid.UUID
	RequestedAt   time.Time
	Status        string
	ExpiresAt     *time.Time
	Approvals     []Decision
}

// Decision is one row of `approvals`.
type Decision struct {
	ApproverID uuid.UUID
	Decision   string
	DecidedAt  time.Time
	Note       string
}

func NewEngine(pool *pgxpool.Pool) *Engine {
	return &Engine{
		pool:      pool,
		callbacks: map[string]Callback{},
		logger:    slog.Default(),
	}
}

// WithLogger overrides the slog logger used to record callback errors.
// Returns the engine for chaining; safe to call once during boot.
func (e *Engine) WithLogger(l *slog.Logger) *Engine {
	if l != nil {
		e.logger = l
	}
	return e
}

// WithErrorObserver wires an audit-side hook that receives every
// callback failure. Engine logs the error first, then invokes the
// observer; observer errors are not propagated. Returns the engine
// for chaining.
func (e *Engine) WithErrorObserver(o ErrorObserver) *Engine {
	e.errorObserver = o
	return e
}

// Register binds a callback to a resource_type. Calling Register twice for
// the same type panics — that's a programming error.
func (e *Engine) Register(resourceType string, cb Callback) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, exists := e.callbacks[resourceType]; exists {
		panic("approvals: callback already registered for " + resourceType)
	}
	e.callbacks[resourceType] = cb
}

// HasCallback reports whether a callback is registered for resourceType.
func (e *Engine) HasCallback(resourceType string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	_, ok := e.callbacks[resourceType]
	return ok
}

// MustHaveCallbacks panics if any of the given resource types has no
// registered callback. Call it at boot AFTER every Register() so a granted
// approval can never become a silent no-op — i.e. a backup deletion or
// restore-point revert that reports "approved" but never runs its side
// effect (the bug this guards against).
func (e *Engine) MustHaveCallbacks(types ...string) {
	e.mu.RLock()
	var missing []string
	for _, t := range types {
		if _, ok := e.callbacks[t]; !ok {
			missing = append(missing, t)
		}
	}
	e.mu.RUnlock()
	if len(missing) > 0 {
		panic("approvals: no callback registered for: " + strings.Join(missing, ", "))
	}
}

// Open creates a pending approval request. Returns an existing pending row
// if one exists for the same (resource_type, resource_id).
func (e *Engine) Open(ctx context.Context, resourceType string, resourceID, requestedBy uuid.UUID, required int, ttl *time.Duration) (uuid.UUID, error) {
	if required < 1 {
		return uuid.Nil, errors.New("required_count must be >= 1")
	}
	// Defensive: never open an approval whose grant would have nowhere to
	// fire. Without this a fully-approved request silently does nothing.
	if !e.HasCallback(resourceType) {
		return uuid.Nil, fmt.Errorf("approvals: no callback registered for resource type %q", resourceType)
	}
	var existing uuid.UUID
	const sel = `SELECT id FROM approval_requests WHERE resource_type = $1 AND resource_id = $2 AND status = 'pending'`
	err := e.pool.QueryRow(ctx, sel, resourceType, resourceID).Scan(&existing)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, err
	}
	id := uuid.New()
	var expiresAt *time.Time
	if ttl != nil {
		t := time.Now().UTC().Add(*ttl)
		expiresAt = &t
	}
	const ins = `
		INSERT INTO approval_requests (id, resource_type, resource_id, required_count, requested_by, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)
	`
	if _, err := e.pool.Exec(ctx, ins, id, resourceType, resourceID, required, requestedBy, expiresAt); err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

// Cancel transitions the pending approval request for (resourceType,
// resourceID) to 'cancelled'. Use it when the underlying operation is
// withdrawn (e.g. a cluster deletion is called off) so the request can never
// later be granted, and so the (resource_type, resource_id) WHERE
// status='pending' slot frees up: a subsequent Open for the same resource
// then creates a fresh, correctly-attributed request instead of being
// deduped onto the original requester's stale row (#5). No-op when there is
// no pending request.
func (e *Engine) Cancel(ctx context.Context, resourceType string, resourceID uuid.UUID) error {
	_, err := e.pool.Exec(ctx,
		`UPDATE approval_requests SET status = 'cancelled'
		   WHERE resource_type = $1 AND resource_id = $2 AND status = 'pending'`,
		resourceType, resourceID)
	return err
}

// Decide records a single approver's vote. Returns the up-to-date Request,
// fires the registered callback when the threshold is reached, and returns
// an error when the actor approves their own request or has already voted.
//
// Separation of duty is absolute: the requester can NEVER approve their own
// request, for any resource type. Every gated operation needs required_count
// = 1, so a single approval always represents two distinct humans (the
// requester who opened it and the one other actor who approved it).
func (e *Engine) Decide(ctx context.Context, requestID, approverID uuid.UUID, decision, note string) (*Request, error) {
	if decision != "approve" && decision != "reject" {
		return nil, errors.New("decision must be approve or reject")
	}
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var (
		resourceType string
		resourceID   uuid.UUID
		required     int
		requestedBy  uuid.UUID
		status       string
		expired      bool
	)
	const sel = `
		SELECT resource_type, resource_id, required_count, requested_by, status,
		       (expires_at IS NOT NULL AND expires_at < now())
		FROM approval_requests WHERE id = $1 FOR UPDATE
	`
	if err := tx.QueryRow(ctx, sel, requestID).Scan(&resourceType, &resourceID, &required, &requestedBy, &status, &expired); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("approval request not found")
		}
		return nil, err
	}
	if status != "pending" {
		return nil, fmt.Errorf("request already %s", status)
	}
	// auth D3: enforce expires_at. It was stored and displayed but never
	// checked on decide — a stale pending request could be approved long
	// after its window. Flip it to 'expired' and refuse the vote.
	if expired {
		if _, err := tx.Exec(ctx, `UPDATE approval_requests SET status = 'expired' WHERE id = $1`, requestID); err != nil {
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("approval request has expired")
	}
	if requestedBy == approverID {
		// Absolute separation-of-duty: the requester can never approve their
		// own request, for any resource type. No exceptions.
		return nil, errors.New("requester cannot approve their own request")
	}

	const ins = `
		INSERT INTO approvals (request_id, approver_id, decision, note)
		VALUES ($1, $2, $3, NULLIF($4, ''))
		ON CONFLICT (request_id, approver_id) DO NOTHING
	`
	tag, err := tx.Exec(ctx, ins, requestID, approverID, decision, note)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, errors.New("you have already voted on this request")
	}

	if decision == "reject" {
		if _, err := tx.Exec(ctx, `UPDATE approval_requests SET status = 'rejected' WHERE id = $1`, requestID); err != nil {
			return nil, err
		}
	}
	var approveCount int
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*) FROM approvals WHERE request_id = $1 AND decision = 'approve'`,
		requestID,
	).Scan(&approveCount); err != nil {
		return nil, err
	}
	granted := false
	if decision == "approve" && approveCount >= required {
		if _, err := tx.Exec(ctx, `UPDATE approval_requests SET status = 'granted' WHERE id = $1`, requestID); err != nil {
			return nil, err
		}
		granted = true
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	if granted {
		e.mu.RLock()
		cb, ok := e.callbacks[resourceType]
		obs := e.errorObserver
		e.mu.RUnlock()
		if ok {
			req := Request{
				ID: requestID, ResourceType: resourceType,
				ResourceID: resourceID, RequiredCount: required,
				CurrentCount: approveCount, RequestedBy: requestedBy,
				Status: "granted",
			}
			if cbErr := cb(ctx, req); cbErr != nil {
				// Do NOT swallow. Log structurally so the granted
				// approval and the failed side-effect are visible
				// in journals; then notify the audit observer so
				// the failure lands in the hash chain.
				if e.logger != nil {
					e.logger.Error("approval callback failed",
						"request_id", requestID,
						"resource_type", resourceType,
						"resource_id", resourceID,
						"err", cbErr)
				}
				if obs != nil {
					obs(ctx, req, cbErr)
				}
			}
		}
	}
	return e.Get(ctx, requestID)
}

// Get returns the current state of an approval request including votes.
func (e *Engine) Get(ctx context.Context, id uuid.UUID) (*Request, error) {
	const sel = `
		SELECT id, resource_type, resource_id, required_count, requested_by, requested_at, status, expires_at
		FROM approval_requests WHERE id = $1
	`
	r := &Request{}
	if err := e.pool.QueryRow(ctx, sel, id).Scan(
		&r.ID, &r.ResourceType, &r.ResourceID, &r.RequiredCount,
		&r.RequestedBy, &r.RequestedAt, &r.Status, &r.ExpiresAt,
	); err != nil {
		return nil, err
	}
	const votes = `SELECT approver_id, decision, decided_at, COALESCE(note, '') FROM approvals WHERE request_id = $1 ORDER BY decided_at`
	rows, err := e.pool.Query(ctx, votes, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var d Decision
		if err := rows.Scan(&d.ApproverID, &d.Decision, &d.DecidedAt, &d.Note); err != nil {
			return nil, err
		}
		r.Approvals = append(r.Approvals, d)
	}
	r.CurrentCount = countApprovals(r.Approvals)
	return r, nil
}

// PendingForActor returns approval requests where the actor is a valid
// approver (not the requester) and has not yet voted.
func (e *Engine) PendingForActor(ctx context.Context, actorID uuid.UUID) ([]Request, error) {
	const q = `
		SELECT ar.id
		FROM approval_requests ar
		WHERE ar.status = 'pending'
		  AND ar.requested_by <> $1
		  AND NOT EXISTS (
		    SELECT 1 FROM approvals a WHERE a.request_id = ar.id AND a.approver_id = $1
		  )
		ORDER BY ar.requested_at DESC
	`
	rows, err := e.pool.Query(ctx, q, actorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Request{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		req, err := e.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, *req)
	}
	return out, nil
}

func countApprovals(d []Decision) int {
	n := 0
	for _, x := range d {
		if x.Decision == "approve" {
			n++
		}
	}
	return n
}

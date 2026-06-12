// SPDX-License-Identifier: AGPL-3.0-or-later
package agents

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Command is the unit of work the console sends to an agent. The kind drives
// the agent-side handler; payload is opaque to the dispatcher.
type Command struct {
	ID      uuid.UUID
	AgentID uuid.UUID
	Kind    string
	Payload map[string]any
	Created time.Time
}

// Dispatcher tracks pending commands per agent and lets the gRPC stream
// drain them. The contract is at-least-once with idempotency by command_id.
type Dispatcher struct {
	pool *pgxpool.Pool
	mu   sync.RWMutex
	subs map[uuid.UUID]chan Command
}

// CATrustUpdatePayload is the broadcast payload kind="ca-trust-update"
// the controlplane peels off and translates into a CATrustUpdate
// ConsoleMessage. PEM is the new CA cert; SPKI is its hex SHA-256
// fingerprint, used by the agent's ack so the console can match the
// ack against the rotation's to_ca_id.
type CATrustUpdatePayload struct {
	PEM  []byte `json:"pem"`
	SPKI string `json:"spki"`
	// CAID is the pki_ca.id of the new CA. The console keeps this in
	// the command payload so it can attribute ack increments to the
	// right rotation row when the agent reconnects.
	CAID uuid.UUID `json:"ca_id"`
}

func NewDispatcher(pool *pgxpool.Pool) *Dispatcher {
	return &Dispatcher{pool: pool, subs: map[uuid.UUID]chan Command{}}
}

// Enqueue persists the command and notifies the connected agent (if any).
func (d *Dispatcher) Enqueue(ctx context.Context, cmd Command) error {
	if cmd.ID == uuid.Nil {
		cmd.ID = uuid.New()
	}
	body, err := json.Marshal(cmd.Payload)
	if err != nil {
		return err
	}
	const q = `
		INSERT INTO agent_commands (id, agent_id, kind, payload)
		VALUES ($1, $2, $3, $4)
	`
	if _, err := d.pool.Exec(ctx, q, cmd.ID, cmd.AgentID, cmd.Kind, body); err != nil {
		return err
	}
	cmd.Created = time.Now().UTC()
	// Hold the read lock across the non-blocking send. Subscribe (on
	// reconnect) and the stream cleanup func close the subscriber channel
	// under the write lock; holding RLock here makes that close mutually
	// exclusive with our send, so the channel cannot be closed between the
	// lookup and the send. Sending on a closed channel panics even inside
	// select/default (#7). The send is non-blocking, so RLock is held only
	// momentarily and cannot deadlock against the write lock.
	d.mu.RLock()
	if ch, ok := d.subs[cmd.AgentID]; ok {
		select {
		case ch <- cmd:
		default:
			// Buffered up to 32; drops route to disk only — agent reconnects
			// will catch up via the queued rows.
		}
	}
	d.mu.RUnlock()
	return nil
}

// Subscribe returns a channel that receives commands for an agent and a
// cancellation func. The gRPC handler invokes this when the stream opens.
func (d *Dispatcher) Subscribe(agentID uuid.UUID) (<-chan Command, func()) {
	ch := make(chan Command, 32)
	d.mu.Lock()
	// I10: if a stale subscription for this agent is still registered (e.g. a
	// reconnect raced the old stream's teardown), close it so its sender
	// goroutine unblocks instead of leaking forever on an orphaned channel.
	if prev, ok := d.subs[agentID]; ok {
		close(prev)
	}
	d.subs[agentID] = ch
	d.mu.Unlock()
	return ch, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if existing, ok := d.subs[agentID]; ok && existing == ch {
			close(existing)
			delete(d.subs, agentID)
		}
	}
}

// MarkSent transitions a queued command to `sent` once the gRPC stream wrote
// the message on the wire.
func (d *Dispatcher) MarkSent(ctx context.Context, id uuid.UUID) error {
	_, err := d.pool.Exec(ctx,
		`UPDATE agent_commands SET status = 'sent', sent_at = now() WHERE id = $1 AND status = 'queued'`, id)
	return err
}

// Ack records the agent's confirmation. `ok` controls success vs failure.
func (d *Dispatcher) Ack(ctx context.Context, id uuid.UUID, ok bool, errMessage string) error {
	status := "acked"
	if !ok {
		status = "failed"
	}
	_, err := d.pool.Exec(ctx,
		`UPDATE agent_commands SET status = $2, acked_at = now(), error_message = NULLIF($3, '') WHERE id = $1`,
		id, status, errMessage)
	return err
}

// BroadcastCATrustUpdate enqueues a `ca-trust-update` command for every
// agent in `agent_certificates`. Agents currently connected receive the
// frame on their stream; offline agents pick it up via the standard
// reconnect-replay path on next handshake. Idempotent — agents that
// already trust the new CA simply ack on receipt without rewriting
// console-ca.pem (the on-disk write is itself idempotent).
func (d *Dispatcher) BroadcastCATrustUpdate(ctx context.Context, payload CATrustUpdatePayload) error {
	rows, err := d.pool.Query(ctx, `
		SELECT DISTINCT agent_id
		FROM agent_certificates
		WHERE agent_id IS NOT NULL
		  AND revoked_at IS NULL
		  AND expires_at > now()
	`)
	if err != nil {
		return err
	}
	var agentIDs []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		agentIDs = append(agentIDs, id)
	}
	rows.Close()
	for _, aid := range agentIDs {
		cmd := Command{
			ID:      uuid.New(),
			AgentID: aid,
			Kind:    "ca-trust-update",
			Payload: map[string]any{
				// PEM is binary, so carry it as base64. This makes the live
				// (in-memory) and reconnect-replay (JSON-persisted) paths
				// agree: storing a raw []byte here works only for the live
				// send because Enqueue's json.Marshal silently base64-encodes
				// it — Pending then unmarshals `pem` as a base64 *string* and
				// the old code shipped that text verbatim as PEM, handing
				// offline agents a corrupt CA anchor during rotation (#8).
				// commandToConsoleMessage base64-decodes this on both paths.
				"pem":   base64.StdEncoding.EncodeToString(payload.PEM),
				"spki":  payload.SPKI,
				"ca_id": payload.CAID.String(),
			},
		}
		if err := d.Enqueue(ctx, cmd); err != nil {
			return err
		}
	}
	return nil
}

// Pending returns the as-yet-unacked commands queued for an agent; used at
// reconnect to replay anything the agent missed.
func (d *Dispatcher) Pending(ctx context.Context, agentID uuid.UUID) ([]Command, error) {
	const q = `
		SELECT id, kind, payload, queued_at FROM agent_commands
		WHERE agent_id = $1 AND status IN ('queued','sent') ORDER BY queued_at
	`
	rows, err := d.pool.Query(ctx, q, agentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	out := []Command{}
	for rows.Next() {
		c := Command{AgentID: agentID}
		var body []byte
		if err := rows.Scan(&c.ID, &c.Kind, &body, &c.Created); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(body, &c.Payload)
		out = append(out, c)
	}
	return out, nil
}

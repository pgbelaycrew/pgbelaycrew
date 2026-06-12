// SPDX-License-Identifier: AGPL-3.0-or-later
// Package notifications wraps the webhook destinations / deliveries store
// and the outbound dispatcher. The dispatcher signs payloads with HMAC and
// retries with exponential backoff up to 6 attempts before abandoning.
package notifications

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/domain"
	"github.com/pgbelaycrew/console/internal/seal"
	pgbcstorage "github.com/pgbelaycrew/console/internal/storage"
)

type Store struct {
	pool *pgxpool.Pool
	seal *seal.Manager
}

func NewStore(pool *pgxpool.Pool, sealMgr *seal.Manager) *Store {
	return &Store{pool: pool, seal: sealMgr}
}

var (
	ErrNotFound = errors.New("notification destination not found")
)

// CreateInput captures the create payload (incl. cleartext secret).
type CreateInput struct {
	Name        string
	ClusterID   *uuid.UUID
	Type        string
	URL         string
	Secret      string
	EventFilter []string
	Enabled     bool
	CreatedBy   uuid.UUID
}

// Destination is the JSON projection (no secret).
type Destination struct {
	ID          uuid.UUID  `json:"id"`
	Name        string     `json:"name"`
	ClusterID   *uuid.UUID `json:"clusterId"`
	Type        string     `json:"type"`
	URL         string     `json:"url"`
	EventFilter []string   `json:"eventFilter"`
	Enabled     bool       `json:"enabled"`
}

// CreateWebhook stores a destination with its HMAC secret encrypted.
func (s *Store) CreateWebhook(ctx context.Context, in CreateInput) (*Destination, error) {
	id := uuid.New()
	encSecret, err := s.seal.Encrypt([]byte(in.Secret))
	if err != nil {
		return nil, err
	}
	filter, _ := json.Marshal(in.EventFilter)
	const q = `
		INSERT INTO webhook_destinations (id, name, cluster_id, type, url, secret_encrypted, event_filter, enabled, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
	`
	if _, err := s.pool.Exec(ctx, q, id, in.Name, in.ClusterID, in.Type, in.URL, encSecret, filter, in.Enabled, in.CreatedBy); err != nil {
		return nil, err
	}
	return s.GetWebhook(ctx, id)
}

// GetWebhook returns a destination (no secret).
func (s *Store) GetWebhook(ctx context.Context, id uuid.UUID) (*Destination, error) {
	const q = `SELECT id, name, cluster_id, type, url, event_filter, enabled FROM webhook_destinations WHERE id = $1`
	d := &Destination{}
	var filter []byte
	if err := s.pool.QueryRow(ctx, q, id).Scan(&d.ID, &d.Name, &d.ClusterID, &d.Type, &d.URL, &filter, &d.Enabled); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	_ = json.Unmarshal(filter, &d.EventFilter)
	return d, nil
}

// ListWebhooks returns every destination.
func (s *Store) ListWebhooks(ctx context.Context) ([]Destination, error) {
	// Single projection rather than SELECT id + GetWebhook-per-row (WP10).
	rows, err := s.pool.Query(ctx,
		`SELECT id, name, cluster_id, type, url, event_filter, enabled
		 FROM webhook_destinations ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Destination{}
	for rows.Next() {
		d := Destination{}
		var filter []byte
		if err := rows.Scan(&d.ID, &d.Name, &d.ClusterID, &d.Type, &d.URL, &filter, &d.Enabled); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(filter, &d.EventFilter)
		out = append(out, d)
	}
	return out, rows.Err()
}

// UpdateWebhook is a thin wrapper around partial updates.
func (s *Store) UpdateWebhook(ctx context.Context, id uuid.UUID, in CreateInput) (*Destination, error) {
	filter, _ := json.Marshal(in.EventFilter)
	const q = `
		UPDATE webhook_destinations SET
			name = COALESCE(NULLIF($2, ''), name),
			url = COALESCE(NULLIF($3, ''), url),
			event_filter = $4,
			enabled = $5
		WHERE id = $1
	`
	tag, err := s.pool.Exec(ctx, q, id, in.Name, in.URL, filter, in.Enabled)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	return s.GetWebhook(ctx, id)
}

// DeleteWebhook removes a destination.
func (s *Store) DeleteWebhook(ctx context.Context, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM webhook_destinations WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// sensitiveKeySubstrings flags payload keys whose values must be redacted
// before persistence. Kept minimal and local; WP9 unifies this with the
// dispatch/walgrender/secretscrub predicate behind a single exported helper.
var sensitiveKeySubstrings = []string{
	"secret", "password", "passphrase", "credential", "token", "bearer",
	"apikey", "api_key", "authorization", "private", "session",
}

const redactedPlaceholder = "[REDACTED]"

// isSensitiveKey reports whether a JSON key is likely to carry a secret.
func isSensitiveKey(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, sub := range sensitiveKeySubstrings {
		if strings.Contains(lower, sub) {
			return true
		}
	}
	return false
}

// redactPayload returns a deep copy of payload with sensitive values masked,
// so persisted event/delivery rows do not retain PII/secrets (H12).
func redactPayload(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if isSensitiveKey(k) {
				out[k] = redactedPlaceholder
				continue
			}
			out[k] = redactPayload(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = redactPayload(val)
		}
		return out
	default:
		return v
	}
}

// FanOut enqueues a webhook delivery for every enabled destination whose
// scope and event filter match the event, and returns how many it enqueued.
// A destination matches when it is global (cluster_id IS NULL) or scoped to
// the event's cluster, AND its event_filter is empty / unset (subscribe-all)
// or contains the event type. The dispatcher's Tick then signs and POSTs the
// enqueued rows. Without this wiring, only the manual TestWebhook handler ever
// enqueued a delivery, so no real event ever fired a webhook (#10).
func (s *Store) FanOut(ctx context.Context, eventType, clusterID string, payload map[string]any) (int, error) {
	// A blank/unparseable cluster id means a global event: only global
	// (cluster_id IS NULL) destinations match it.
	var cid *uuid.UUID
	if clusterID != "" {
		if parsed, err := uuid.Parse(clusterID); err == nil {
			cid = &parsed
		}
	}
	const q = `
		SELECT id FROM webhook_destinations
		WHERE enabled
		  AND (cluster_id IS NULL OR cluster_id = $2)
		  AND (
		        jsonb_typeof(event_filter) <> 'array'
		        OR jsonb_array_length(event_filter) = 0
		        OR event_filter @> to_jsonb($1::text)
		      )
	`
	rows, err := s.pool.Query(ctx, q, eventType, cid)
	if err != nil {
		return 0, err
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		if _, err := s.EnqueueDelivery(ctx, id, eventType, payload); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// EnqueueDelivery persists a delivery row for the dispatcher.
func (s *Store) EnqueueDelivery(ctx context.Context, destinationID uuid.UUID, eventType string, payload map[string]any) (uuid.UUID, error) {
	id := uuid.New()
	body, _ := json.Marshal(redactPayload(payload))
	const q = `
		INSERT INTO webhook_deliveries (id, destination_id, event_id, event_type, payload, next_retry_at)
		VALUES ($1, $2, gen_random_uuid(), $3, $4, now())
	`
	_, err := s.pool.Exec(ctx, q, id, destinationID, eventType, body)
	return id, err
}

// Dispatcher walks pending deliveries, signs, sends, retries.
type Dispatcher struct {
	store        *Store
	client       *http.Client
	allowPrivate bool
}

// maxWebhookRedirects bounds how many redirects a webhook delivery follows;
// each hop is still re-checked by the SSRF-guarded dialer.
const maxWebhookRedirects = 3

// maxWebhookRespBody caps how much of the destination's response we read, so a
// hostile endpoint cannot make us buffer an unbounded body.
const maxWebhookRespBody = 64 << 10

// NewDispatcher builds a dispatcher whose HTTP client refuses
// loopback/link-local/private/metadata targets (C4 / webhook SSRF). Set
// allowPrivate only in the validation harness, where the sink is an in-network
// http service.
func NewDispatcher(store *Store, allowPrivate bool) *Dispatcher {
	hc := pgbcstorage.SafeHTTPClient(allowPrivate)
	hc.Timeout = 5 * time.Second
	hc.CheckRedirect = func(_ *http.Request, via []*http.Request) error {
		if len(via) >= maxWebhookRedirects {
			return fmt.Errorf("stopped after %d redirects", maxWebhookRedirects)
		}
		return nil
	}
	return &Dispatcher{store: store, client: hc, allowPrivate: allowPrivate}
}

// claimWindow is how far into the future a claimed-but-not-yet-sent delivery's
// next_retry_at is pushed while this dispatcher works it. Concurrent ticks
// won't re-select it during that window; if this dispatcher crashes mid-send
// the row naturally becomes eligible again after the window without manual
// intervention.
const claimWindow = 2 * time.Minute

// Tick processes pending deliveries (called by river cron).
//
// H4: claim the candidate rows inside a transaction with FOR UPDATE SKIP
// LOCKED so two overlapping dispatchers (or two consoles) never select the
// same delivery and double-POST it. We don't hold the row lock across the
// (slow) HTTP send — instead we advance next_retry_at by claimWindow under
// the lock and commit, which both deduplicates concurrent ticks and reclaims
// the row automatically if this process dies before recording the result.
func (d *Dispatcher) Tick(ctx context.Context) error {
	type delivery struct {
		id, destID uuid.UUID
		eventType  string
		payload    []byte
		attempts   int
		url        string
		encSecret  []byte
	}

	tx, err := d.store.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	const q = `
		SELECT wd.id, wd.destination_id, wd.event_type, wd.payload, wd.attempts,
		       de.url, de.secret_encrypted
		FROM webhook_deliveries wd
		JOIN webhook_destinations de ON de.id = wd.destination_id
		WHERE wd.delivered_at IS NULL AND wd.abandoned_at IS NULL
		  AND wd.next_retry_at <= now() AND de.enabled
		ORDER BY wd.next_retry_at LIMIT 100
		FOR UPDATE OF wd SKIP LOCKED
	`
	rows, err := tx.Query(ctx, q)
	if err != nil {
		return err
	}
	pending := []delivery{}
	for rows.Next() {
		var dr delivery
		if err := rows.Scan(&dr.id, &dr.destID, &dr.eventType, &dr.payload, &dr.attempts, &dr.url, &dr.encSecret); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, dr)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// Claim the locked rows by pushing next_retry_at out of the selection
	// window, then commit to release the locks before sending.
	for _, dl := range pending {
		if _, err := tx.Exec(ctx,
			`UPDATE webhook_deliveries SET next_retry_at = now() + $2 WHERE id = $1`,
			dl.id, claimWindow); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}

	for _, dl := range pending {
		secret, err := d.store.seal.Decrypt(dl.encSecret)
		if err != nil {
			_ = d.markAbandoned(ctx, dl.id, "decrypt secret: "+err.Error())
			continue
		}
		err = d.send(ctx, dl.url, dl.eventType, dl.payload, secret)
		if err != nil {
			d.scheduleRetry(ctx, dl.id, dl.attempts+1, err.Error())
			continue
		}
		_ = d.markDelivered(ctx, dl.id)
	}
	return nil
}

func (d *Dispatcher) send(ctx context.Context, rawURL, eventType string, payload, secret []byte) error {
	// Enforce a safe scheme before dialing. https is required in the guarded
	// (production) mode; the validation harness (allowPrivate) also permits
	// http to the in-network sink.
	u, err := neturl.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid webhook url: %w", err)
	}
	if u.Scheme != "https" && (!d.allowPrivate || u.Scheme != "http") {
		return fmt.Errorf("webhook url must be https (got %q)", u.Scheme)
	}
	url := rawURL
	ts := fmt.Sprintf("%d", time.Now().Unix())
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(ts))
	mac.Write([]byte{'.'})
	mac.Write(payload)
	sig := hex.EncodeToString(mac.Sum(nil))
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-PgBelayCrew-Signature", "t="+ts+",v1="+sig)
	req.Header.Set("X-PgBelayCrew-Event", eventType)
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	io.Copy(io.Discard, io.LimitReader(resp.Body, maxWebhookRespBody)) //nolint:errcheck
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return fmt.Errorf("non-2xx: %d", resp.StatusCode)
}

func (d *Dispatcher) markDelivered(ctx context.Context, id uuid.UUID) error {
	_, err := d.store.pool.Exec(ctx,
		`UPDATE webhook_deliveries SET delivered_at = now(), last_attempt_at = now(), attempts = attempts + 1 WHERE id = $1`, id)
	return err
}

func (d *Dispatcher) markAbandoned(ctx context.Context, id uuid.UUID, reason string) error {
	_, err := d.store.pool.Exec(ctx,
		`UPDATE webhook_deliveries SET abandoned_at = now(), last_error = $2 WHERE id = $1`, id, reason)
	return err
}

func (d *Dispatcher) scheduleRetry(ctx context.Context, id uuid.UUID, attempts int, reason string) {
	if attempts >= 6 {
		_ = d.markAbandoned(ctx, id, reason)
		return
	}
	backoff := time.Duration(1<<attempts) * 30 * time.Second // 30s, 60s, 2m, 4m, 8m, 16m
	_, _ = d.store.pool.Exec(ctx,
		`UPDATE webhook_deliveries SET attempts = $2, last_attempt_at = now(),
		 last_error = $3, next_retry_at = now() + $4 WHERE id = $1`,
		id, attempts, reason, backoff)
}

// replayTolerance is how far a signature timestamp may deviate from now
// before Verify rejects it as a replay (H12). Accepts skew in both
// directions to tolerate modest clock drift.
const replayTolerance = 5 * time.Minute

// Verify takes a delivery payload + signature header and checks the HMAC and
// timestamp freshness. Handy for receiver-side test harnesses.
func Verify(secret, payload []byte, header string) error {
	// header format: "t=<unix>,v1=<hex>"
	var ts, sig string
	for _, part := range splitOnComma(header) {
		k, v, ok := splitOnEquals(part)
		if !ok {
			continue
		}
		switch k {
		case "t":
			ts = v
		case "v1":
			sig = v
		}
	}
	if ts == "" || sig == "" {
		return errors.New("invalid signature header")
	}
	// Reject stale (or future-dated) timestamps before the constant-time
	// comparison so a captured signature cannot be replayed indefinitely.
	tsUnix, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return errors.New("invalid signature timestamp")
	}
	if skew := time.Since(time.Unix(tsUnix, 0)); skew > replayTolerance || skew < -replayTolerance {
		return errors.New("signature timestamp outside replay window")
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(ts))
	mac.Write([]byte{'.'})
	mac.Write(payload)
	expected := hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(expected), []byte(sig)) {
		return errors.New("invalid signature")
	}
	return nil
}

func splitOnComma(s string) []string {
	out := []string{}
	cur := ""
	for _, c := range s {
		if c == ',' {
			out = append(out, cur)
			cur = ""
			continue
		}
		cur += string(c)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

func splitOnEquals(s string) (string, string, bool) {
	for i, c := range s {
		if c == '=' {
			return s[:i], s[i+1:], true
		}
	}
	return "", "", false
}

// PersistEvent writes critical events to event_log for replay (24h).
func (s *Store) PersistEvent(ctx context.Context, evt domain.AuditEntry) error {
	// Redact sensitive keys in Details before persistence (H12) without
	// mutating the caller's entry.
	if evt.Details != nil {
		if red, ok := redactPayload(evt.Details).(map[string]any); ok {
			evt.Details = red
		}
	}
	body, _ := json.Marshal(evt)
	_, err := s.pool.Exec(ctx,
		`INSERT INTO event_log (type, payload, persistent) VALUES ($1, $2, true)`,
		evt.Action, body,
	)
	return err
}

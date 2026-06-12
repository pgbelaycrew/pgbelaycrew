// SPDX-License-Identifier: AGPL-3.0-or-later
package api

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
)

// Page describes a slice of a paginated resource.
type Page[T any] struct {
	Data       []T    `json:"data"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// Cursor is the canonical opaque cursor format (id+timestamp).
// We canonicalise on (createdAt, id) tie-break to remain stable when items
// share a timestamp.
//
// SECURITY (E12): cursors are UNSIGNED base64 JSON — a client can forge any
// (CreatedAt, ID) pair. This is only safe because every list query MUST
// re-apply the caller's actor/cluster scope in its WHERE clause INDEPENDENT
// of the cursor; the cursor positions WITHIN that already-scoped keyset and
// must never be the sole tenant boundary. A forged cursor can at most skip
// the caller's own rows, never seek into another tenant's data. DecodeCursor
// additionally validates the ID shape (uuid.Parse) so a malformed/injected
// cursor id is rejected before it reaches a query.
type Cursor struct {
	CreatedAt time.Time `json:"t"`
	ID        string    `json:"i"`
}

// Encode returns the base64url representation of the cursor.
func (c Cursor) Encode() string {
	b, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeCursor parses a cursor returned from a previous page.
func DecodeCursor(s string) (*Cursor, error) {
	if s == "" {
		return nil, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("invalid cursor encoding: %w", err)
	}
	var c Cursor
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("invalid cursor payload: %w", err)
	}
	if c.ID == "" {
		return nil, errors.New("cursor missing id")
	}
	// Validate the ID shape (E12): every paginated resource keys on a UUID,
	// so reject a cursor whose id is not a well-formed UUID before it can
	// reach a query.
	if _, err := uuid.Parse(c.ID); err != nil {
		return nil, errors.New("invalid cursor id")
	}
	return &c, nil
}

// PageParams parses cursor+limit query parameters with sane defaults.
type PageParams struct {
	Cursor *Cursor
	Limit  int
}

// DefaultLimit is applied when no limit query parameter is supplied.
const DefaultLimit = 50

// MaxLimit caps the per-page size.
const MaxLimit = 200

// ParsePage extracts cursor and limit from the request query.
func ParsePage(r *http.Request) (PageParams, error) {
	q := r.URL.Query()
	limit := DefaultLimit
	if raw := q.Get("limit"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			return PageParams{}, errors.New("limit must be a positive integer")
		}
		if v > MaxLimit {
			v = MaxLimit
		}
		limit = v
	}
	cursor, err := DecodeCursor(q.Get("cursor"))
	if err != nil {
		return PageParams{}, err
	}
	return PageParams{Cursor: cursor, Limit: limit}, nil
}

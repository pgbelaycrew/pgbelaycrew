// SPDX-License-Identifier: AGPL-3.0-or-later
package pki

import (
	"crypto/x509"
	"sync"
)

// Holder is a thread-safe slot for the active *CA plus the trust pool of
// CAs that we still accept as `ClientCAs` on the gRPC listener but no
// longer sign with. The active pointer is built once at boot (or whenever
// a rotation flips) and threaded into every handler that needs to issue
// from "the" CA; the trust pool composition is computed by status — the
// gRPC listener calls BuildClientCAPool() through a GetConfigForClient
// callback so trust changes take effect on the next handshake without a
// listener restart.
//
// Handlers tolerate a nil active pointer by returning 503 — this is what
// lets a fresh deployment boot in `uninitialized` state, accept the
// operator's Init password through the UI, and bring up the agent gRPC
// plane in the same process.
type Holder struct {
	mu sync.RWMutex
	// active is the row currently signing. Always exactly one CA when
	// the system is unsealed; nil while sealed.
	active *CA
	// trusted carries every additional CA whose certificate the gRPC
	// listener should accept as a `ClientCA`: rows in status `pending`
	// (newly minted, agents being trust-propagated to it) plus rows in
	// status `retiring` / `compromised` whose old leaves still need to
	// validate during the trust window.
	trusted []*CA
	// onPoolChange fires whenever the active pointer or trust slice
	// changes so the gRPC listener can rebuild its `ClientCAs` cache.
	onPoolChange func()
}

// NewHolder returns an empty Holder.
func NewHolder() *Holder { return &Holder{} }

// Set stores the active CA. Subsequent Active() calls return it. Calling
// Set with the same CA twice is a no-op; calling with nil clears the
// slot (used at shutdown / seal time). Trust pool callers see the new
// active CA in the pool on the next BuildClientCAPool().
func (h *Holder) Set(ca *CA) {
	h.mu.Lock()
	h.active = ca
	cb := h.onPoolChange
	h.mu.Unlock()
	if cb != nil {
		cb()
	}
}

// Get returns the active CA, or nil if none is loaded yet. Kept for
// backwards compatibility — new code should call Active().
func (h *Holder) Get() *CA { return h.Active() }

// Active returns the currently signing CA, or nil while sealed.
func (h *Holder) Active() *CA {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.active
}

// Trusted returns the slice of CAs that are not active but still in the
// trust pool (pending / retiring / compromised). The returned slice is a
// copy — callers may mutate it freely.
func (h *Holder) Trusted() []*CA {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]*CA, len(h.trusted))
	copy(out, h.trusted)
	return out
}

// SetTrusted replaces the trust pool slice atomically. The active CA is
// not part of this slice — it's tracked separately through Set().
func (h *Holder) SetTrusted(cas []*CA) {
	h.mu.Lock()
	h.trusted = append(h.trusted[:0:0], cas...)
	cb := h.onPoolChange
	h.mu.Unlock()
	if cb != nil {
		cb()
	}
}

// All returns every CA in scope: active first (if any), then every
// trusted-but-not-active row. Used by the API handler that lists CA
// rows for the security UI and by BuildClientCAPool.
func (h *Holder) All() []*CA {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]*CA, 0, len(h.trusted)+1)
	if h.active != nil {
		out = append(out, h.active)
	}
	out = append(out, h.trusted...)
	return out
}

// BuildClientCAPool returns an *x509.CertPool seeded with every CA the
// listener should accept as a `ClientCA`: the active CA + every row in
// the trusted slice. Returns nil if no CA is loaded yet (the gRPC
// listener will refuse to accept connections in that case).
func (h *Holder) BuildClientCAPool() *x509.CertPool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	pool := x509.NewCertPool()
	any := false
	if h.active != nil {
		pool.AddCert(h.active.Cert)
		any = true
	}
	for _, ca := range h.trusted {
		if ca == nil || ca.Cert == nil {
			continue
		}
		pool.AddCert(ca.Cert)
		any = true
	}
	if !any {
		return nil
	}
	return pool
}

// OnPoolChange registers a callback fired whenever Set / SetTrusted
// updates the holder. The gRPC listener uses this to invalidate any
// cached *tls.Config so the next handshake sees the new pool.
func (h *Holder) OnPoolChange(cb func()) {
	h.mu.Lock()
	h.onPoolChange = cb
	h.mu.Unlock()
}

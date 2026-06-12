// SPDX-License-Identifier: AGPL-3.0-or-later
package controlplane

import (
	"context"
	"time"
)

// expiryCheckInterval is the cadence at which the agent re-evaluates its
// own cert expiry. Hourly is plenty: a 90-day cert that we want to renew
// at 60 days has 30 days of headroom, so even if the console push misses
// 24 ticks in a row we still rotate well before expiry.
const expiryCheckInterval = time.Hour

// renewalRatio is the fraction of the cert's total lifetime that must
// remain before we consider it "fresh". Below this threshold we start
// nagging operators / metrics scrapers; we never auto-rotate from the
// agent side because that's the console's job.
//
// 1/3 corresponds to "rotate at 2/3 of lifetime", which is the standard
// PKI guidance: enough headroom that a single missed renewal cycle
// doesn't trip an outage, not so much that revocation latency spikes.
const renewalRatio = 1.0 / 3.0

// RunExpiryWatcher updates the cert-expiry metric and emits a warning log
// once the live cert has consumed more than (1 - renewalRatio) of its
// validity window. It does NOT mutate the cert or trigger a rotation:
// rotation is a privileged operation owned by the console (which runs the
// CA). This watcher's job is purely to surface impending expiry so the
// other side has time to act.
//
// Returns when ctx is cancelled.
func (m *Manager) RunExpiryWatcher(ctx context.Context) error {
	tick := time.NewTicker(expiryCheckInterval)
	defer tick.Stop()
	// Also fire immediately on start so the metric is non-zero before the
	// first tick lands.
	m.checkExpiryOnce()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			m.checkExpiryOnce()
		}
	}
}

func (m *Manager) checkExpiryOnce() {
	if m.certs == nil {
		return
	}
	leaf := m.certs.Current()
	if leaf == nil {
		return
	}
	now := time.Now()
	remaining := leaf.NotAfter.Sub(now)
	m.deps.Metrics.CertExpiresInSeconds.Set(remaining.Seconds())
	totalLife := leaf.NotAfter.Sub(leaf.NotBefore)
	if totalLife <= 0 {
		return
	}
	if remaining <= 0 {
		// Already expired — handshakes will fail. Make this loud so an
		// alert can fire even if no other path has noticed.
		m.deps.Logger.Error("client cert is expired",
			"not_after", leaf.NotAfter,
			"serial", leaf.SerialNumber.String())
		return
	}
	if float64(remaining)/float64(totalLife) <= renewalRatio {
		m.deps.Logger.Warn("client cert nearing expiry; rotation overdue",
			"not_after", leaf.NotAfter,
			"remaining", remaining.Round(time.Minute).String(),
			"serial", leaf.SerialNumber.String())
	}
}

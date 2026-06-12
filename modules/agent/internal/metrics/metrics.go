// SPDX-License-Identifier: AGPL-3.0-or-later
// Package metrics owns the Prometheus collectors exposed on
// 127.0.0.1:9234/metrics. Every subsystem registers its own collectors here
// to keep them discoverable.
package metrics

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Set groups every collector the agent exposes. Each subsystem augments
// this struct in its own file to keep the registration surface explicit.
type Set struct {
	Reg                  *prometheus.Registry
	Up                   prometheus.Gauge
	Info                 *prometheus.GaugeVec
	ConsoleConnected     prometheus.Gauge
	ConsoleReconnects    prometheus.Counter
	CommandAcks          *prometheus.CounterVec
	CertExpiresInSeconds prometheus.Gauge
	PgReachable          prometheus.Gauge
	PgRole               *prometheus.GaugeVec
	PgArchiveFailed      prometheus.Counter
	PgWalAge             prometheus.Gauge
	BackupRunning        *prometheus.GaugeVec
	BackupCompleted      *prometheus.CounterVec
	BackupSize           *prometheus.GaugeVec
	BackupDuration       *prometheus.HistogramVec
	WalPushFailures      prometheus.Counter
	ConfigDrift          prometheus.Gauge
	ConfigApplyTotal     *prometheus.CounterVec
	ConfigSnapshotAge    prometheus.Gauge
	VerificationRunning  *prometheus.GaugeVec
	VerificationTotal    *prometheus.CounterVec
	VerificationRTO      *prometheus.HistogramVec
	RestoreRunning       *prometheus.GaugeVec
	RestoreTotal         *prometheus.CounterVec
	RestoreDuration      *prometheus.HistogramVec
	RestorePointTotal    *prometheus.CounterVec
	RestorePointDuration prometheus.Histogram
	UpdatePinSkips       prometheus.Counter
	UpdateTotal          *prometheus.CounterVec
}

// New initialises every collector and registers them on the dedicated
// registry returned via Set.Reg.
func New(buildInfo map[string]string) *Set {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector())
	reg.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	factory := promauto.With(reg)
	s := &Set{Reg: reg}
	s.Up = factory.NewGauge(prometheus.GaugeOpts{Name: "pgbelaycrew_agent_up", Help: "1 if the agent is alive."})
	s.Up.Set(1)
	s.Info = factory.NewGaugeVec(prometheus.GaugeOpts{Name: "pgbelaycrew_agent_info", Help: "Build metadata."}, []string{"version", "commit"})
	if v, ok := buildInfo["version"]; ok {
		s.Info.WithLabelValues(v, buildInfo["commit"]).Set(1)
	}
	s.ConsoleConnected = factory.NewGauge(prometheus.GaugeOpts{Name: "pgbelaycrew_agent_console_connected", Help: "1 when the gRPC stream is alive."})
	s.ConsoleReconnects = factory.NewCounter(prometheus.CounterOpts{Name: "pgbelaycrew_agent_console_reconnects_total", Help: "Reconnect attempts."})
	s.CommandAcks = factory.NewCounterVec(prometheus.CounterOpts{Name: "pgbelaycrew_agent_command_acks_total", Help: "Commands acked."}, []string{"kind", "status"})
	s.CertExpiresInSeconds = factory.NewGauge(prometheus.GaugeOpts{Name: "pgbelaycrew_agent_cert_expires_in_seconds", Help: "Time-to-expiry of the active client cert."})

	s.PgReachable = factory.NewGauge(prometheus.GaugeOpts{Name: "pgbelaycrew_pg_reachable", Help: "1 when local Postgres is reachable."})
	s.PgRole = factory.NewGaugeVec(prometheus.GaugeOpts{Name: "pgbelaycrew_pg_role", Help: "Postgres role indicator."}, []string{"role"})
	s.PgArchiveFailed = factory.NewCounter(prometheus.CounterOpts{Name: "pgbelaycrew_pg_archive_failed_total", Help: "WAL archive failures observed."})
	s.PgWalAge = factory.NewGauge(prometheus.GaugeOpts{Name: "pgbelaycrew_pg_last_archived_wal_age_seconds", Help: "Age of the last archived WAL."})

	s.BackupRunning = factory.NewGaugeVec(prometheus.GaugeOpts{Name: "pgbelaycrew_backup_running", Help: "1 while a backup is in flight."}, []string{"type"})
	s.BackupCompleted = factory.NewCounterVec(prometheus.CounterOpts{Name: "pgbelaycrew_backup_completed_total", Help: "Backups completed by result."}, []string{"type", "result"})
	s.BackupSize = factory.NewGaugeVec(prometheus.GaugeOpts{Name: "pgbelaycrew_backup_size_bytes", Help: "Size of the last successful backup."}, []string{"type"})
	s.BackupDuration = factory.NewHistogramVec(prometheus.HistogramOpts{Name: "pgbelaycrew_backup_duration_seconds", Buckets: prometheus.ExponentialBuckets(10, 2, 12)}, []string{"type"})
	s.WalPushFailures = factory.NewCounter(prometheus.CounterOpts{Name: "pgbelaycrew_wal_push_failures_total", Help: "wal-g wal-push failures."})

	s.ConfigDrift = factory.NewGauge(prometheus.GaugeOpts{Name: "pgbelaycrew_config_drift", Help: "1 when local config diverges from the console-declared baseline."})
	s.ConfigApplyTotal = factory.NewCounterVec(prometheus.CounterOpts{Name: "pgbelaycrew_config_apply_total", Help: "Config apply outcomes."}, []string{"result"})
	s.ConfigSnapshotAge = factory.NewGauge(prometheus.GaugeOpts{Name: "pgbelaycrew_config_snapshot_age_seconds", Help: "Age of the last ConfigSnapshot push."})

	s.VerificationRunning = factory.NewGaugeVec(prometheus.GaugeOpts{Name: "pgbelaycrew_verification_running", Help: "1 while a verification runs."}, []string{"level"})
	s.VerificationTotal = factory.NewCounterVec(prometheus.CounterOpts{Name: "pgbelaycrew_verification_total", Help: "Verifications by outcome."}, []string{"level", "result"})
	s.VerificationRTO = factory.NewHistogramVec(prometheus.HistogramOpts{Name: "pgbelaycrew_verification_rto_seconds", Buckets: prometheus.ExponentialBuckets(30, 2, 12)}, []string{"level"})

	s.RestoreRunning = factory.NewGaugeVec(prometheus.GaugeOpts{Name: "pgbelaycrew_restore_running", Help: "1 while a restore runs."}, []string{"intent"})
	s.RestoreTotal = factory.NewCounterVec(prometheus.CounterOpts{Name: "pgbelaycrew_restore_total", Help: "Restores by outcome."}, []string{"intent", "result"})
	s.RestoreDuration = factory.NewHistogramVec(prometheus.HistogramOpts{Name: "pgbelaycrew_restore_duration_seconds", Buckets: prometheus.ExponentialBuckets(10, 2, 14)}, []string{"intent"})

	s.RestorePointTotal = factory.NewCounterVec(prometheus.CounterOpts{Name: "pgbelaycrew_restore_point_create_total", Help: "Restore point creations by outcome."}, []string{"result"})
	s.RestorePointDuration = factory.NewHistogram(prometheus.HistogramOpts{Name: "pgbelaycrew_restore_point_create_duration_seconds", Buckets: prometheus.ExponentialBuckets(0.5, 2, 10)})

	s.UpdatePinSkips = factory.NewCounter(prometheus.CounterOpts{Name: "pgbelaycrew_agent_update_pinned_skips_total", Help: "Auto-update attempts blocked by version_pin."})
	s.UpdateTotal = factory.NewCounterVec(prometheus.CounterOpts{Name: "pgbelaycrew_agent_update_total", Help: "Auto-update outcomes."}, []string{"result"})
	return s
}

// Handler returns the HTTP handler that serves /metrics.
func (s *Set) Handler() http.Handler {
	return promhttp.HandlerFor(s.Reg, promhttp.HandlerOpts{Registry: s.Reg})
}

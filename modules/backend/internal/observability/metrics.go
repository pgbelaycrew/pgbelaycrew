// SPDX-License-Identifier: AGPL-3.0-or-later
package observability

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Metrics groups the application's Prometheus collectors. Business-domain
// counters live next to the modules that emit them; technical metrics
// (HTTP/queue/DB) are registered here.
type Metrics struct {
	HTTPRequestsTotal    *prometheus.CounterVec
	HTTPRequestDuration  *prometheus.HistogramVec
	HTTPInFlight         prometheus.Gauge
	IdempotencyHits      prometheus.Counter
	IdempotencyConflicts prometheus.Counter
	JobQueueDepth        *prometheus.GaugeVec
}

func NewMetrics(reg prometheus.Registerer) *Metrics {
	if reg == nil {
		reg = prometheus.DefaultRegisterer
	}
	factory := promauto.With(reg)
	return &Metrics{
		HTTPRequestsTotal: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "pgbc_http_requests_total",
			Help: "HTTP requests served by the console.",
		}, []string{"method", "route", "code"}),
		HTTPRequestDuration: factory.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "pgbc_http_request_duration_seconds",
			Help:    "HTTP request latency.",
			Buckets: prometheus.ExponentialBuckets(0.005, 2, 12),
		}, []string{"method", "route"}),
		HTTPInFlight: factory.NewGauge(prometheus.GaugeOpts{
			Name: "pgbc_http_in_flight_requests",
			Help: "Number of HTTP requests currently being served.",
		}),
		IdempotencyHits: factory.NewCounter(prometheus.CounterOpts{
			Name: "pgbc_idempotency_hits_total",
			Help: "POST requests served from the idempotency cache.",
		}),
		IdempotencyConflicts: factory.NewCounter(prometheus.CounterOpts{
			Name: "pgbc_idempotency_conflicts_total",
			Help: "Idempotency-Key reuse with diverging request bodies.",
		}),
		JobQueueDepth: factory.NewGaugeVec(prometheus.GaugeOpts{
			Name: "pgbc_job_queue_depth",
			Help: "Pending jobs in the river queue.",
		}, []string{"queue"}),
	}
}

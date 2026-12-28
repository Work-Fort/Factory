// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Work-Fort/Factory/internal/app"
)

// Metrics is the registry behind GET /metrics, shared by the listeners. No
// series names a namespace, repository or caller, since anyone may read them.
type Metrics struct {
	registry *prometheus.Registry
	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
}

// NewMetrics returns the service's metrics.
func NewMetrics(version string, health *app.Health, registry *app.Registry) *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "factory_http_requests_total", Help: "HTTP requests answered, by route, method and status.",
		}, []string{"route", "method", "status"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "factory_http_request_duration_seconds", Help: "Time to answer an HTTP request, by route.",
			Buckets: []float64{.005, .025, .1, .5, 1, 5, 30, 120, 600},
		}, []string{"route"}),
	}
	m.registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.requests, m.duration,
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "factory_build_info", Help: "Always 1, with the running version.",
			ConstLabels: prometheus.Labels{"version": version},
		}, func() float64 { return 1 }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "factory_database_up", Help: "Whether the database answers.",
		}, func() float64 {
			if health.OK(context.Background()) {
				return 1
			}
			return 0
		}),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "factory_transfers", Help: "Registry requests under way that hold a slot.",
		}, func() float64 { return float64(registry.Transfers()) }),
		storageCollector{registry},
	)
	return m
}

// storageCollector reads how the copies in object storage stand, once per scrape.
type storageCollector struct{ registry *app.Registry }

var (
	pendingBlobs = prometheus.NewDesc("factory_blob_replication_pending_blobs", "Blobs that wait to be replicated, or to be replicated in another format.", nil, nil)
	pendingBytes = prometheus.NewDesc("factory_blob_replication_pending_bytes", "Size of the blobs that wait to be replicated.", nil, nil)
	oldestAge    = prometheus.NewDesc("factory_blob_replication_oldest_age_seconds", "How long the first of the waiting blobs has waited; 0 without any.", nil, nil)
	stalled      = prometheus.NewDesc("factory_blob_replication_stalled", "Whether that is as long as replication_stall_age_seconds.", nil, nil)
	replications = prometheus.NewDesc("factory_blob_replication_total", "Attempts to replicate a blob, by result.", []string{"result"}, nil)
	hydrations   = prometheus.NewDesc("factory_blob_hydration_total", "Attempts to bring a blob back to the local disk, by result.", []string{"result"}, nil)
	encrypted    = prometheus.NewDesc("factory_blob_remote_encrypted_blobs", "Blobs that object storage has encrypted.", nil, nil)
	plaintext    = prometheus.NewDesc("factory_blob_remote_plaintext_blobs", "Blobs that object storage has in plain.", nil, nil)
	cleanup      = prometheus.NewDesc("factory_blob_plaintext_cleanup_pending", "Plain objects that were replaced and are still to be deleted from object storage.", nil, nil)
	incidents    = prometheus.NewDesc("factory_blob_durability_incidents_total", "Times that the only copy of a blob was found missing.", nil, nil)
)

// Describe implements prometheus.Collector.
func (storageCollector) Describe(out chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{pendingBlobs, pendingBytes, oldestAge, stalled, replications, hydrations, encrypted, plaintext, cleanup, incidents} {
		out <- d
	}
}

const collectTimeout = 2 * time.Second

// Collect implements prometheus.Collector. Without the database the gauges are
// left out, rather than saying that all is well.
func (c storageCollector) Collect(out chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), collectTimeout)
	defer cancel()
	s, err := c.registry.StorageStatus(ctx)
	gauge := func(d *prometheus.Desc, v float64) { out <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v) }
	if err != nil {
		slog.Warn("metrics: could not read the replication backlog", "err", err)
	} else {
		gauge(pendingBlobs, float64(s.Backlog.Blobs))
		gauge(pendingBytes, float64(s.Backlog.Bytes))
		gauge(oldestAge, s.OldestAge.Seconds())
		stall := 0.0
		if s.Stalled {
			stall = 1
		}
		gauge(stalled, stall)
		gauge(encrypted, float64(s.Holdings.Encrypted.Blobs))
		gauge(plaintext, float64(s.Holdings.Plain.Blobs))
		gauge(cleanup, float64(s.Holdings.PlainRemovals))
	}
	count := func(d *prometheus.Desc, n int64, labels ...string) {
		out <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, float64(n), labels...)
	}
	for d, r := range map[*prometheus.Desc]app.Results{replications: s.Replications, hydrations: s.Hydrations} {
		count(d, r.OK, "ok")
		count(d, r.Error, "error")
		count(d, r.Fenced, "fenced")
	}
	count(incidents, s.Incidents)
}

func (m *Metrics) handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// count records what next answers, by the route of mux. Labels come from fixed sets, so made-up paths
// and methods can't add series.
func (m *Metrics) count(mux *http.ServeMux, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		_, route := mux.Handler(r)
		if route == "/v2/" {
			if kind, _, _ := parseRegistryPath(strings.TrimPrefix(r.URL.Path, "/v2/")); kind != "" {
				route += kind
			}
		}
		method := r.Method
		switch method {
		case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		default:
			method = "other"
		}
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		defer func() { // also when a handler panics to cut the connection
			m.requests.WithLabelValues(route, method, strconv.Itoa(rec.status)).Inc()
			m.duration.WithLabelValues(route).Observe(time.Since(start).Seconds())
		}()
		next.ServeHTTP(rec, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wrote {
		r.status, r.wrote = code, true
	}
	r.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the connection.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

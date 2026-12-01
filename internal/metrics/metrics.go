// Package metrics defines the server's Prometheus metrics (design.md
// §11.4). Every role serves them at GET /metrics on its HTTP port. Labels
// never carry paths, emails or user ids.
package metrics

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Handler serves the default registry, which also holds the Go runtime and
// process collectors.
func Handler() http.Handler { return promhttp.Handler() }

// Register adds GET /metrics to mux.
func Register(mux *http.ServeMux) { mux.Handle("GET /metrics", Handler()) }

var latencyBuckets = []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30}

// API (gRPC).
var (
	RPCRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "dbx_rpc_requests_total",
		Help: "gRPC requests by method and status code.",
	}, []string{"method", "code"})
	RPCDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "dbx_rpc_duration_seconds",
		Help:    "gRPC request latency by method.",
		Buckets: latencyBuckets,
	}, []string{"method"})
	Commits = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "dbx_commits_total",
		Help: "CommitFile results: ok, noop, need_blocks, conflict, quota_exceeded.",
	}, []string{"result"})
	Propagation = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "dbx_change_propagation_seconds",
		Help:    "Time from a revision's commit to another device listing it, for changes under 10 minutes old.",
		Buckets: []float64{.1, .25, .5, 1, 2, 3, 5, 10, 30, 60, 120, 300, 600},
	})
	Catchup = promauto.NewCounter(prometheus.CounterOpts{
		Name: "dbx_change_catchup_total",
		Help: "Changes listed by another device more than 10 minutes after commit (offline catch-up).",
	})
	DeviceRevocations = promauto.NewCounter(prometheus.CounterOpts{
		Name: "dbx_device_revocations_total",
		Help: "Devices revoked.",
	})
)

// Notify.
var (
	NotifyConnections = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "dbx_notify_connections",
		Help: "Open notification WebSocket connections.",
	})
	NotifyMessages = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "dbx_notify_messages_total",
		Help: "Messages sent to notification clients by type.",
	}, []string{"type"})
	NotifyDisconnects = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "dbx_notify_disconnects_total",
		Help: "Notification connections closed by reason.",
	}, []string{"reason"})
)

// Worker.
var (
	WorkerRuns = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "dbx_worker_runs_total",
		Help: "Worker job runs by job and result (ok, error).",
	}, []string{"job", "result"})
	WorkerLastSuccess = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "dbx_worker_last_success_timestamp_seconds",
		Help: "Unix time of the last successful run of a worker job.",
	}, []string{"job"})
	WorkerDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "dbx_worker_duration_seconds",
		Help:    "Worker job run time.",
		Buckets: prometheus.ExponentialBuckets(1, 4, 8),
	}, []string{"job"})
	RevisionsDeleted = promauto.NewCounter(prometheus.CounterOpts{
		Name: "dbx_versions_revisions_deleted_total",
		Help: "Expired revisions deleted.",
	})
	TrashPurged = promauto.NewCounter(prometheus.CounterOpts{
		Name: "dbx_trash_entries_purged_total",
		Help: "Entries removed from the trash for good after the retention period.",
	})
	GCBlocksDeleted = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "dbx_gc_blocks_deleted_total",
		Help: "Blocks deleted by GC by state (pending, gc_candidate).",
	}, []string{"state"})
	GCBytesDeleted = promauto.NewCounter(prometheus.CounterOpts{
		Name: "dbx_gc_bytes_deleted_total",
		Help: "Bytes of blocks deleted by GC.",
	})
	GCRefcountDrift = promauto.NewCounter(prometheus.CounterOpts{
		Name: "dbx_gc_refcount_drift_total",
		Help: "GC candidates still referenced by a revision (refcount drift); never deleted.",
	})
	StorageLogical = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "dbx_storage_logical_bytes",
		Help: "Sum of the users' used bytes (latest versions of live files).",
	})
	StoragePhysical = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "dbx_storage_physical_bytes",
		Help: "Sum of the sizes of committed blocks.",
	})
	ReconcileMissing = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "dbx_reconcile_missing_blocks",
		Help: "Committed blocks whose object is missing, found by the last reconcile (data loss).",
	})
	ReconcileOrphans = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "dbx_reconcile_orphan_objects",
		Help: "Objects without a blocks row found by the last reconcile.",
	})
)

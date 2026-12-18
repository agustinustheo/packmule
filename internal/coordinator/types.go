// Package coordinator implements the opt-in HTTP coordinator for routed Packmule
// runner pools, providing authenticated agent heartbeats, accurate multi-host
// slot capacity accounting, and atomic idempotent runner reservations.
package coordinator

import "time"

// ReservationLabelPrefix is the reserved label namespace for per-reservation
// JIT runner labels. Routers may not request labels with this prefix directly.
const ReservationLabelPrefix = "packmule-res-"

// Reservation states.
const (
	StatePending      = "pending"
	StateProvisioning = "provisioning"
	StateReady        = "ready"
	StateRunning      = "running"
	StateCompleted    = "completed"
	StateExpired      = "expired"
	StateCancelled    = "cancelled"
	StateFailed       = "failed"
)

// UpdateCleaned is reported by an agent once it has torn down (or confirmed
// non-existence of) a cancelled or expired reservation's runner.
const UpdateCleaned = "cleaned"

// HeartbeatRequest is posted by a packmule agent for its coordinated runner pools.
type HeartbeatRequest struct {
	Host  string       `json:"host"`
	Pools []PoolReport `json:"pools"`
}

// PoolReport describes one coordinated runner pool's capacity and reservation
// progress on an agent host.
type PoolReport struct {
	Pool          string   `json:"pool"`
	Scope         string   `json:"scope"`
	Repos         []string `json:"repos"`
	Labels        []string `json:"labels"`
	AcceptingWork bool     `json:"accepting_work"`
	Reason        string   `json:"reason,omitempty"`
	MaxVMs        int      `json:"max_vms"`
	SlotsPerVM    int      `json:"slots_per_vm"`
	RunningVMs    int      `json:"running_vms"`
	InFlightVMs   int      `json:"in_flight_vms"`
	WarmIdleSlots int      `json:"warm_idle_slots"`
	// WarmCacheSlots counts the warm idle slots whose caches are warm for
	// the pool's current warm files (runner.warm). nil, from an older agent,
	// counts all warm idle slots.
	WarmCacheSlots   *int                `json:"warm_cache_slots,omitempty"`
	BusySlots        int                 `json:"busy_slots"`
	UnavailableSlots int                 `json:"unavailable_slots"`
	BoundIDs         []string            `json:"bound_ids,omitempty"`
	Reservations     []ReservationUpdate `json:"reservations,omitempty"`
}

// ReservationUpdate reports an agent's observed state for a reservation.
type ReservationUpdate struct {
	ID         string `json:"id"`
	State      string `json:"state"`
	VM         string `json:"vm,omitempty"`
	Slot       int    `json:"slot,omitempty"`
	RunnerID   int64  `json:"runner_id,omitempty"`
	RunnerName string `json:"runner_name,omitempty"`
	Error      string `json:"error,omitempty"`
}

// HeartbeatResponse returns the coordinator's active and cleanup-pending
// reservations assigned to the heartbeating host.
type HeartbeatResponse struct {
	ServerTime   time.Time          `json:"server_time"`
	HostTTLSec   int                `json:"host_ttl_seconds"`
	Reservations []AgentReservation `json:"reservations"`
	// Features lists the optional heartbeat fields this coordinator reads.
	// An agent sends such a field only when the coordinator lists it: the
	// coordinator rejects a heartbeat with a field it does not know.
	Features []string `json:"features,omitempty"`
}

// FeatureWarmCacheSlots says that the coordinator reads
// PoolReport.WarmCacheSlots.
const FeatureWarmCacheSlots = "warm_cache_slots"

// AgentReservation is the coordinator's view of one reservation sent to its
// assigned agent host.
type AgentReservation struct {
	ID         string    `json:"id"`
	Pool       string    `json:"pool"`
	Repo       string    `json:"repo"`
	Labels     []string  `json:"labels"`
	Label      string    `json:"label"`
	State      string    `json:"state"`
	RunnerID   int64     `json:"runner_id,omitempty"`
	RunnerName string    `json:"runner_name,omitempty"`
	VM         string    `json:"vm,omitempty"`
	Slot       int       `json:"slot,omitempty"`
	ExpiresAt  time.Time `json:"expires_at"`
	// Cancel is true when the reservation was cancelled or expired and the
	// agent must tear down any idle runner and report UpdateCleaned.
	Cancel bool `json:"cancel,omitempty"`
}

// ReserveRequest asks the coordinator to atomically reserve one runner slot.
type ReserveRequest struct {
	IdempotencyKey string   `json:"idempotency_key"`
	Repo           string   `json:"repo"`
	Labels         []string `json:"labels"`
	WarmOnly       bool     `json:"warm_only,omitempty"`
	TTLSeconds     int      `json:"ttl_seconds,omitempty"`
}

// ReservationResponse describes a reservation returned to a router.
type ReservationResponse struct {
	ID             string    `json:"id"`
	IdempotencyKey string    `json:"idempotency_key"`
	State          string    `json:"state"`
	Host           string    `json:"host"`
	Pool           string    `json:"pool"`
	Repo           string    `json:"repo"`
	Labels         []string  `json:"labels"`
	Label          string    `json:"label"`
	RunnerLabels   []string  `json:"runner_labels"`
	RunnerName     string    `json:"runner_name,omitempty"`
	Error          string    `json:"error,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	ExpiresAt      time.Time `json:"expires_at"`
}

// ErrorResponse is returned on HTTP 4xx/5xx responses.
type ErrorResponse struct {
	Status string `json:"status,omitempty"`
	Error  string `json:"error"`
}

// StatusResponse is returned by GET /v1/status (agent auth).
type StatusResponse struct {
	ServerTime   time.Time             `json:"server_time"`
	Hosts        []HostStatus          `json:"hosts"`
	Reservations []ReservationResponse `json:"reservations"`
}

// HostStatus summarizes one host known to the coordinator.
type HostStatus struct {
	Host          string       `json:"host"`
	LastHeartbeat time.Time    `json:"last_heartbeat"`
	Stale         bool         `json:"stale"`
	Pools         []PoolStatus `json:"pools"`
}

// PoolStatus summarizes one pool's live capacity accounting.
type PoolStatus struct {
	Pool                 string   `json:"pool"`
	Scope                string   `json:"scope"`
	Repos                []string `json:"repos"`
	Labels               []string `json:"labels"`
	AcceptingWork        bool     `json:"accepting_work"`
	Reason               string   `json:"reason,omitempty"`
	MaxSlots             int      `json:"max_slots"`
	RunningVMs           int      `json:"running_vms"`
	InFlightVMs          int      `json:"in_flight_vms"`
	BusySlots            int      `json:"busy_slots"`
	UnavailableSlots     int      `json:"unavailable_slots"`
	InFlightReservations int      `json:"in_flight_reservations"`
	AvailableSlots       int      `json:"available_slots"`
	WarmAvailableSlots   int      `json:"warm_available_slots"`
	// CacheWarmSlots are the warm available slots whose caches are warm for
	// the pool's current warm files (runner.warm).
	CacheWarmSlots int `json:"cache_warm_slots"`
}

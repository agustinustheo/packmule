// Package coordinator implements the opt-in HTTP coordinator for routed Packmule
// runner pools.
package coordinator

import "time"

const (
	ReservationLabelPrefix = "packmule-res-"

	StatePending      = "pending"
	StateProvisioning = "provisioning"
	StateReady        = "ready"
	StateRunning      = "running"
	StateCompleted    = "completed"
	StateExpired      = "expired"
	StateCancelled    = "cancelled"
	StateFailed       = "failed"

	UpdateCleaned = "cleaned"

	FeatureWarmCacheSlots = "warm_cache_slots"
	FeatureLongPoll       = "long_poll"
	FeatureHostPreference = "host_preference"
)

type HeartbeatRequest struct {
	Host       string       `json:"host"`
	Preference *int         `json:"preference,omitempty"`
	Pools      []PoolReport `json:"pools"`
}

type PoolReport struct {
	Pool             string              `json:"pool"`
	Scope            string              `json:"scope"`
	Repos            []string            `json:"repos"`
	Labels           []string            `json:"labels"`
	AcceptingWork    bool                `json:"accepting_work"`
	Reason           string              `json:"reason,omitempty"`
	MaxVMs           int                 `json:"max_vms"`
	SlotsPerVM       int                 `json:"slots_per_vm"`
	RunningVMs       int                 `json:"running_vms"`
	InFlightVMs      int                 `json:"in_flight_vms"`
	WarmIdleSlots    int                 `json:"warm_idle_slots"`
	WarmCacheSlots   *int                `json:"warm_cache_slots,omitempty"`
	BusySlots        int                 `json:"busy_slots"`
	UnavailableSlots int                 `json:"unavailable_slots"`
	BoundIDs         []string            `json:"bound_ids,omitempty"`
	Reservations     []ReservationUpdate `json:"reservations,omitempty"`
}

type ReservationUpdate struct {
	ID         string `json:"id"`
	State      string `json:"state"`
	VM         string `json:"vm,omitempty"`
	Slot       int    `json:"slot,omitempty"`
	RunnerID   int64  `json:"runner_id,omitempty"`
	RunnerName string `json:"runner_name,omitempty"`
	Error      string `json:"error,omitempty"`
}

type HeartbeatResponse struct {
	ServerTime   time.Time          `json:"server_time"`
	HostTTLSec   int                `json:"host_ttl_seconds"`
	Reservations []AgentReservation `json:"reservations"`
	Features     []string           `json:"features,omitempty"`
}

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
	Cancel     bool      `json:"cancel,omitempty"`
}

type ReserveRequest struct {
	IdempotencyKey string   `json:"idempotency_key"`
	Repo           string   `json:"repo"`
	Labels         []string `json:"labels"`
	WarmOnly       bool     `json:"warm_only,omitempty"`
	TTLSeconds     int      `json:"ttl_seconds,omitempty"`
}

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

type ErrorResponse struct {
	Status string `json:"status,omitempty"`
	Error  string `json:"error"`
}

type StatusResponse struct {
	ServerTime   time.Time             `json:"server_time"`
	Hosts        []HostStatus          `json:"hosts"`
	Reservations []ReservationResponse `json:"reservations"`
}

type HostStatus struct {
	Host          string       `json:"host"`
	Preference    int          `json:"preference,omitempty"`
	LastHeartbeat time.Time    `json:"last_heartbeat"`
	Stale         bool         `json:"stale"`
	Pools         []PoolStatus `json:"pools"`
}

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
	CacheWarmSlots       int      `json:"cache_warm_slots"`
}

package coordinator

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/github"
)

const (
	defaultHostTTL           = 45 * time.Second
	defaultReservationTTL    = 10 * time.Minute
	defaultMinReservationTTL = 30 * time.Second
	defaultMaxReservationTTL = 15 * time.Minute
	defaultRetention         = time.Hour
	maxLongPollWait          = 25 * time.Second
	maxRequestBodyBytes      = 1 << 20
	maxErrorMessageLen       = 256
	maxRequestedLabels       = 50
	maxFullReasons           = 5
)

var (
	idempotencyKeyRe = regexp.MustCompile(`^[A-Za-z0-9_.:/@-]{1,128}$`)
	reservationIDRe  = regexp.MustCompile(`^res_[0-9a-f]{24}$`)
)

// ServerConfig configures a Coordinator HTTP server.
type ServerConfig struct {
	AgentToken            string
	RouterToken           string
	HostTTL               time.Duration
	DefaultReservationTTL time.Duration
	MinReservationTTL     time.Duration
	MaxReservationTTL     time.Duration
	Retention             time.Duration
	AllowedRepos          []string
	Log                   *log.Logger
	Now                   func() time.Time
}

// Server is the Packmule coordinator HTTP handler and in-memory state engine.
type Server struct {
	agentHash  [32]byte
	routerHash [32]byte
	hostTTL    time.Duration
	defaultTTL time.Duration
	minTTL     time.Duration
	maxTTL     time.Duration
	retention  time.Duration
	allowRepos map[string]bool
	log        *log.Logger
	now        func() time.Time
	mux        *http.ServeMux

	mu            sync.Mutex
	hosts         map[string]*hostEntry
	reservations  map[string]*reservation
	active        map[string]*reservation // non-terminal or cleanupPending
	byIdempotency map[string]string
	usedLabels    map[string]bool
	hostNotify    map[string]chan struct{}
	resNotify     map[string]chan struct{}
}

type hostEntry struct {
	host          string
	preference    int
	lastHeartbeat time.Time
	pools         map[string]*poolEntry
}

type poolEntry struct {
	report  PoolReport
	repoSet map[string]bool
}

type reservation struct {
	id, idempotencyKey, state, host, pool, repo string
	labels                                      []string
	normLabels, label, vm, runnerName, errMsg   string
	warmOnly, delivered, cleanupPending         bool
	slot                                        int
	runnerID                                    int64
	createdAt, updatedAt, expiresAt             time.Time
}

func defDur(v, d time.Duration) time.Duration {
	if v <= 0 {
		return d
	}
	return v
}

// NewServer validates cfg and constructs a coordinator Server.
func NewServer(cfg ServerConfig) (*Server, error) {
	agentTok, routerTok := strings.TrimSpace(cfg.AgentToken), strings.TrimSpace(cfg.RouterToken)
	if agentTok == "" {
		return nil, errors.New("coordinator requires a non-empty agent token")
	}
	if routerTok == "" {
		return nil, errors.New("coordinator requires a non-empty router token")
	}
	agentHash, routerHash := sha256.Sum256([]byte(agentTok)), sha256.Sum256([]byte(routerTok))
	if subtle.ConstantTimeCompare(agentHash[:], routerHash[:]) == 1 {
		return nil, errors.New("coordinator agent token and router token must be distinct")
	}
	minTTL := defDur(cfg.MinReservationTTL, defaultMinReservationTTL)
	maxTTL := defDur(cfg.MaxReservationTTL, defaultMaxReservationTTL)
	if maxTTL < minTTL {
		return nil, fmt.Errorf("max reservation TTL (%s) must be >= min reservation TTL (%s)", maxTTL, minTTL)
	}
	defTTL := max(minTTL, min(maxTTL, defDur(cfg.DefaultReservationTTL, defaultReservationTTL)))
	allowRepos := map[string]bool{}
	for _, r := range cfg.AllowedRepos {
		if r = strings.TrimSpace(r); r == "" {
			continue
		}
		if !config.ValidRepoName(r) {
			return nil, fmt.Errorf("allowed repo %q must be owner/name", r)
		}
		allowRepos[strings.ToLower(r)] = true
	}
	logger, nowFn := cfg.Log, cfg.Now
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	if nowFn == nil {
		nowFn = time.Now
	}

	s := &Server{
		agentHash:     agentHash,
		routerHash:    routerHash,
		hostTTL:       defDur(cfg.HostTTL, defaultHostTTL),
		defaultTTL:    defTTL,
		minTTL:        minTTL,
		maxTTL:        maxTTL,
		retention:     defDur(cfg.Retention, defaultRetention),
		allowRepos:    allowRepos,
		log:           logger,
		now:           nowFn,
		hosts:         map[string]*hostEntry{},
		reservations:  map[string]*reservation{},
		active:        map[string]*reservation{},
		byIdempotency: map[string]string{},
		usedLabels:    map[string]bool{},
		hostNotify:    map[string]chan struct{}{},
		resNotify:     map[string]chan struct{}{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, map[string]bool{"ok": true}) })
	mux.HandleFunc("POST /v1/agents/heartbeat", s.requireAuth(s.agentHash, s.handleHeartbeat))
	mux.HandleFunc("GET /v1/status", s.requireAuth(s.agentHash, s.handleStatus))
	mux.HandleFunc("POST /v1/reservations", s.requireAuth(s.routerHash, s.handleReserve))
	mux.HandleFunc("GET /v1/reservations/{id}", s.requireAuth(s.routerHash, s.handleGetReservation))
	mux.HandleFunc("POST /v1/reservations/cancel-by-key", s.requireAuth(s.routerHash, s.handleCancelReservation))
	mux.HandleFunc("POST /v1/reservations/{id}/cancel", s.requireAuth(s.routerHash, s.handleCancelReservation))
	s.mux = mux
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

func (s *Server) requireAuth(wantHash [32]byte, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if len(auth) <= 7 || !strings.EqualFold(auth[:7], "Bearer ") {
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing bearer token")
			return
		}
		got := sha256.Sum256([]byte(strings.TrimSpace(auth[7:])))
		if subtle.ConstantTimeCompare(got[:], wantHash[:]) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized", "invalid token")
			return
		}
		next(w, r)
	}
}

func parseWait(r *http.Request) time.Duration {
	raw := strings.TrimSpace(r.URL.Query().Get("wait"))
	if raw == "" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0
	}
	return min(d, maxLongPollWait)
}

func (s *Server) hostChanLocked(host string) chan struct{} {
	ch := s.hostNotify[host]
	if ch == nil {
		ch = make(chan struct{})
		s.hostNotify[host] = ch
	}
	return ch
}

func (s *Server) notifyHostLocked(host string) {
	if ch := s.hostNotify[host]; ch != nil {
		close(ch)
		delete(s.hostNotify, host)
	}
}

func (s *Server) resChanLocked(id string) chan struct{} {
	ch := s.resNotify[id]
	if ch == nil {
		ch = make(chan struct{})
		s.resNotify[id] = ch
	}
	return ch
}

func (s *Server) notifyResLocked(id string) {
	if ch := s.resNotify[id]; ch != nil {
		close(ch)
		delete(s.resNotify, id)
	}
}

func (s *Server) syncActiveLocked(res *reservation) {
	if !res.isTerminal() || res.cleanupPending {
		s.active[res.id] = res
	} else {
		delete(s.active, res.id)
	}
}

func (s *Server) hostReservationsLocked(host string) ([]AgentReservation, bool) {
	var out []AgentReservation
	urgent := false
	for _, res := range s.active {
		if res.host != host {
			continue
		}
		needsCancel := (res.state == StateCancelled || res.state == StateExpired) && res.cleanupPending
		if res.isTerminal() && !needsCancel {
			continue
		}
		if res.state == StatePending {
			res.delivered = true
			urgent = true
		}
		if needsCancel {
			urgent = true
		}
		out = append(out, AgentReservation{
			ID: res.id, Pool: res.pool, Repo: res.repo, Labels: append([]string(nil), res.labels...),
			Label: res.label, State: res.state, RunnerID: res.runnerID, RunnerName: res.runnerName,
			VM: res.vm, Slot: res.slot, ExpiresAt: res.expiresAt, Cancel: needsCancel,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, urgent
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	var req HeartbeatRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if !config.ValidHostName(req.Host) {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid host name")
		return
	}
	seenPools := map[string]bool{}
	for _, p := range req.Pools {
		if !config.ValidPoolName(p.Pool) {
			writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("invalid pool name %q", p.Pool))
			return
		}
		if seenPools[p.Pool] {
			writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("duplicate pool %q", p.Pool))
			return
		}
		seenPools[p.Pool] = true
		if p.MaxVMs < 0 || p.SlotsPerVM < 1 || p.RunningVMs < 0 || p.InFlightVMs < 0 || p.WarmIdleSlots < 0 || p.BusySlots < 0 || p.UnavailableSlots < 0 {
			writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("pool %q has invalid slot or VM counts", p.Pool))
			return
		}
		for _, repo := range p.Repos {
			if !config.ValidRepoName(repo) {
				writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("pool %q has invalid repo %q", p.Pool, repo))
				return
			}
		}
		for _, lbl := range p.Labels {
			if !config.ValidLabelName(lbl) {
				writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("pool %q has invalid label %q", p.Pool, lbl))
				return
			}
		}
	}

	now := s.now().UTC()
	s.mu.Lock()
	s.sweepLocked(now)

	h, existed := s.hosts[req.Host]
	if !existed {
		h = &hostEntry{host: req.Host, pools: map[string]*poolEntry{}}
		s.hosts[req.Host] = h
		s.log.Printf("coordinator: host %s registered (%d pools)", req.Host, len(req.Pools))
	} else if now.Sub(h.lastHeartbeat) > s.hostTTL {
		s.log.Printf("coordinator: host %s recovered", req.Host)
	}
	h.lastHeartbeat = now
	if req.Preference != nil {
		h.preference = *req.Preference
	} else {
		h.preference = 0
	}

	newPools := map[string]*poolEntry{}
	for _, p := range req.Pools {
		repoSet := map[string]bool{}
		for _, rp := range p.Repos {
			repoSet[strings.ToLower(rp)] = true
		}
		cp := p
		cp.Reservations = nil
		newPools[p.Pool] = &poolEntry{report: cp, repoSet: repoSet}
	}
	h.pools = newPools

	for _, res := range s.active {
		if res.host == req.Host && newPools[res.pool] == nil && res.isUnstarted() {
			res.state, res.errMsg, res.cleanupPending, res.updatedAt = StateFailed, "pool is no longer reported by host", false, now
			s.syncActiveLocked(res)
			s.notifyResLocked(res.id)
		}
	}
	for _, p := range req.Pools {
		for _, u := range p.Reservations {
			if res := s.reservations[u.ID]; res != nil && res.host == req.Host && res.pool == p.Pool {
				s.applyAgentUpdateLocked(res, u, now)
			}
		}
	}
	for _, p := range newPools {
		for _, id := range p.report.BoundIDs {
			r := s.reservations[id]
			if r == nil || r.host != req.Host || r.pool != p.report.Pool || !r.holdsSlot() {
				p.report.UnavailableSlots++
			}
		}
		p.report.BoundIDs = nil
	}

	out, urgent := s.hostReservationsLocked(req.Host)
	wait := parseWait(r)
	if s.hostTTL > 0 {
		wait = min(wait, max(time.Second, s.hostTTL/2))
	}
	if wait > 0 && !urgent {
		ch := s.hostChanLocked(req.Host)
		s.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-ch:
		case <-timer.C:
		case <-r.Context().Done():
			timer.Stop()
			return
		}
		timer.Stop()
		now = s.now().UTC()
		s.mu.Lock()
		if cur := s.hosts[req.Host]; cur != nil {
			cur.lastHeartbeat = now
		}
		s.sweepActiveLocked(now)
		out, _ = s.hostReservationsLocked(req.Host)
	}
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, HeartbeatResponse{
		ServerTime:   now,
		HostTTLSec:   int(s.hostTTL.Seconds()),
		Reservations: out,
		Features:     []string{FeatureWarmCacheSlots, FeatureLongPoll, FeatureHostPreference},
	})
}

func (s *Server) applyAgentUpdateLocked(res *reservation, u ReservationUpdate, now time.Time) {
	if u.VM != "" {
		res.vm = u.VM
	}
	if u.Slot > 0 {
		res.slot = u.Slot
	}
	if u.RunnerID > 0 {
		res.runnerID = u.RunnerID
	}
	if u.RunnerName != "" {
		res.runnerName = u.RunnerName
	}
	prevState := res.state
	if res.state == StateCancelled || res.state == StateExpired {
		if u.State == UpdateCleaned || u.State == StateRunning || u.State == StateCompleted || (u.State == StateFailed && res.runnerID == 0) {
			res.cleanupPending, res.updatedAt = false, now
			s.syncActiveLocked(res)
		}
		return
	}
	if res.state == StateCompleted || res.state == StateFailed {
		return
	}
	switch u.State {
	case StateProvisioning:
		if res.state == StatePending || res.state == StateProvisioning {
			res.state, res.delivered, res.updatedAt = StateProvisioning, true, now
		}
	case StateReady:
		if res.isUnstarted() && res.runnerID > 0 {
			if res.state != StateReady {
				res.expiresAt = now.Add(res.expiresAt.Sub(res.createdAt))
				s.log.Printf("coordinator: reservation %s ready on %s/%s (runner %s)", res.id, res.host, res.pool, res.runnerName)
			}
			res.state, res.delivered, res.updatedAt = StateReady, true, now
		}
	case StateRunning:
		if res.state != StateRunning {
			s.log.Printf("coordinator: reservation %s running on %s/%s", res.id, res.host, res.pool)
		}
		res.state, res.delivered, res.cleanupPending, res.updatedAt = StateRunning, true, false, now
	case StateCompleted:
		if res.state == StateProvisioning || res.state == StateReady || res.state == StateRunning {
			s.log.Printf("coordinator: reservation %s completed on %s/%s", res.id, res.host, res.pool)
			res.state, res.cleanupPending, res.updatedAt = StateCompleted, false, now
		}
	case StateFailed:
		if res.isUnstarted() {
			msg := sanitizeError(u.Error)
			if msg == "" {
				msg = "provisioning failed"
			}
			s.log.Printf("coordinator: reservation %s failed on %s/%s: %s", res.id, res.host, res.pool, msg)
			res.state, res.errMsg, res.cleanupPending, res.updatedAt = StateFailed, msg, false, now
		}
	}
	s.syncActiveLocked(res)
	if res.state != prevState {
		s.notifyResLocked(res.id)
	}
}

type poolCandidate struct {
	host, pool                                                string
	preference, available, warmAvailable, cachedAvail, flight int
}

func betterCandidate(a, b poolCandidate) bool {
	if a.preference != b.preference {
		return a.preference > b.preference
	}
	if (a.cachedAvail > 0) != (b.cachedAvail > 0) {
		return a.cachedAvail > 0
	}
	aWarm, bWarm := a.warmAvailable > 0, b.warmAvailable > 0
	if aWarm != bWarm {
		return aWarm
	}
	if aWarm && a.warmAvailable != b.warmAvailable {
		return a.warmAvailable > b.warmAvailable
	}
	if a.available != b.available {
		return a.available > b.available
	}
	if a.flight != b.flight {
		return a.flight < b.flight
	}
	if a.host != b.host {
		return a.host < b.host
	}
	return a.pool < b.pool
}

func (s *Server) handleReserve(w http.ResponseWriter, r *http.Request) {
	var req ReserveRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if !idempotencyKeyRe.MatchString(req.IdempotencyKey) {
		writeError(w, http.StatusBadRequest, "bad_request", "idempotency_key is required and must match [A-Za-z0-9_.:/@-]{1,128}")
		return
	}
	if !config.ValidRepoName(req.Repo) {
		writeError(w, http.StatusBadRequest, "bad_request", "repo must be owner/name")
		return
	}
	if len(s.allowRepos) > 0 && !s.allowRepos[strings.ToLower(req.Repo)] {
		writeError(w, http.StatusForbidden, "forbidden", "repository is not allowed by coordinator")
		return
	}
	if len(req.Labels) == 0 || len(req.Labels) > maxRequestedLabels {
		writeError(w, http.StatusBadRequest, "bad_request", "labels must contain between 1 and 50 entries")
		return
	}
	for _, lbl := range req.Labels {
		if !config.ValidLabelName(lbl) {
			writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("invalid label %q", lbl))
			return
		}
		if strings.HasPrefix(strings.ToLower(lbl), ReservationLabelPrefix) {
			writeError(w, http.StatusBadRequest, "bad_request", "requested labels may not use the reserved packmule-res- prefix")
			return
		}
	}
	if req.TTLSeconds < 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "ttl_seconds must not be negative")
		return
	}
	ttl := s.defaultTTL
	if req.TTLSeconds > 0 {
		ttl = max(s.minTTL, min(s.maxTTL, time.Duration(req.TTLSeconds)*time.Second))
	}

	normLabels, repoLower, now := canonicalLabels(req.Labels), strings.ToLower(req.Repo), s.now().UTC()
	s.mu.Lock()
	s.sweepLocked(now)

	if existing := s.reservations[s.byIdempotency[req.IdempotencyKey]]; existing != nil {
		if strings.ToLower(existing.repo) != repoLower || existing.normLabels != normLabels || existing.warmOnly != req.WarmOnly {
			s.mu.Unlock()
			writeError(w, http.StatusConflict, "conflict", "idempotency_key already used for a different routing requirements")
			return
		}
		resp := existing.toResponse()
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, resp)
		return
	}

	var (
		chosen    poolCandidate
		hasChosen bool
		reasons   []string
	)
	counts := s.slotCountsLocked()
	for _, h := range s.hosts {
		if s.isStaleLocked(h, now) {
			continue
		}
		for _, pe := range h.pools {
			if !pe.repoSet[repoLower] || !github.MatchesLabels(req.Labels, pe.report.Labels) {
				continue
			}
			avail, warmAvail, cached, inFlight := counts[pe].capacity(pe.report)
			if !pe.report.AcceptingWork || avail <= 0 || (req.WarmOnly && warmAvail == 0) {
				if pe.report.Reason != "" && pe.report.AcceptingWork && avail <= 0 {
					reasons = append(reasons, h.host+"/"+pe.report.Pool+": "+pe.report.Reason)
				}
				continue
			}
			cand := poolCandidate{h.host, pe.report.Pool, h.preference, avail, warmAvail, cached, inFlight}
			if !hasChosen || betterCandidate(cand, chosen) {
				chosen, hasChosen = cand, true
			}
		}
	}
	if !hasChosen {
		s.mu.Unlock()
		msg := "no available runner capacity for requested repository and labels"
		if len(reasons) > 0 {
			sort.Strings(reasons)
			more := ""
			if len(reasons) > maxFullReasons {
				more = fmt.Sprintf("; and %d more", len(reasons)-maxFullReasons)
				reasons = reasons[:maxFullReasons]
			}
			msg += ": " + strings.Join(reasons, "; ") + more
		}
		writeError(w, http.StatusConflict, "full", msg)
		return
	}

	id, label, err := s.nextReservationIDLocked()
	if err != nil {
		s.mu.Unlock()
		writeError(w, http.StatusInternalServerError, "internal_error", "cannot generate reservation id")
		return
	}
	res := &reservation{
		id: id, idempotencyKey: req.IdempotencyKey, state: StatePending,
		host: chosen.host, pool: chosen.pool, repo: req.Repo,
		labels: append([]string(nil), req.Labels...), normLabels: normLabels,
		warmOnly: req.WarmOnly, label: label,
		createdAt: now, updatedAt: now, expiresAt: now.Add(ttl),
	}
	s.reservations[res.id] = res
	s.active[res.id] = res
	s.byIdempotency[res.idempotencyKey] = res.id
	s.usedLabels[res.label] = true
	s.notifyHostLocked(res.host)
	s.log.Printf("coordinator: reserved %s on %s/%s for %s (label %s, ttl %s)", res.id, res.host, res.pool, res.repo, res.label, ttl)
	resp := res.toResponse()
	s.mu.Unlock()

	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) lookupReservationLocked(id string, now time.Time) *reservation {
	if !reservationIDRe.MatchString(id) {
		return nil
	}
	if res := s.reservations[id]; res != nil {
		s.expireLocked(id, res, now)
	}
	return s.reservations[id]
}

func (s *Server) handleGetReservation(w http.ResponseWriter, r *http.Request) {
	id, wait := r.PathValue("id"), parseWait(r)
	s.mu.Lock()
	res := s.lookupReservationLocked(id, s.now().UTC())
	if res == nil {
		s.mu.Unlock()
		writeError(w, http.StatusNotFound, "not_found", "reservation not found")
		return
	}
	if wait > 0 && (res.state == StatePending || res.state == StateProvisioning) {
		ch := s.resChanLocked(id)
		s.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-ch:
		case <-timer.C:
		case <-r.Context().Done():
			timer.Stop()
			return
		}
		timer.Stop()
		s.mu.Lock()
		res = s.lookupReservationLocked(id, s.now().UTC())
		if res == nil {
			s.mu.Unlock()
			writeError(w, http.StatusNotFound, "not_found", "reservation not found")
			return
		}
	}
	resp := res.toResponse()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCancelReservation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		var req struct{ Key string `json:"idempotency_key"` }
		if decodeJSON(w, r, &req) != nil || !idempotencyKeyRe.MatchString(req.Key) {
			writeError(w, http.StatusBadRequest, "bad_request", "invalid cancellation key")
			return
		}
		s.mu.Lock()
		id = s.byIdempotency[req.Key]
		s.mu.Unlock()
	}
	now := s.now().UTC()
	s.mu.Lock()
	res := s.lookupReservationLocked(id, now)
	if res == nil {
		s.mu.Unlock()
		writeError(w, http.StatusNotFound, "not_found", "reservation not found")
		return
	}
	status := http.StatusOK
	switch {
	case res.state == StateRunning || res.state == StateCompleted:
		status = http.StatusConflict
	case res.isUnstarted():
		needsCleanup := res.delivered || res.state != StatePending
		res.state, res.cleanupPending, res.updatedAt = StateCancelled, needsCleanup, now
		s.syncActiveLocked(res)
		if needsCleanup {
			s.notifyHostLocked(res.host)
		}
		s.notifyResLocked(res.id)
		s.log.Printf("coordinator: reservation %s cancelled on %s/%s (cleanup_pending=%v)", res.id, res.host, res.pool, needsCleanup)
	}
	resp := res.toResponse()
	s.mu.Unlock()
	writeJSON(w, status, resp)
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	now := s.now().UTC()
	s.mu.Lock()
	s.sweepLocked(now)
	counts := s.slotCountsLocked()
	out := StatusResponse{
		ServerTime:   now,
		Hosts:        make([]HostStatus, 0, len(s.hosts)),
		Reservations: make([]ReservationResponse, 0, len(s.reservations)),
	}
	for _, h := range s.hosts {
		stale := s.isStaleLocked(h, now)
		hs := HostStatus{Host: h.host, Preference: h.preference, LastHeartbeat: h.lastHeartbeat, Stale: stale, Pools: make([]PoolStatus, 0, len(h.pools))}
		for _, pe := range h.pools {
			avail, warmAvail, cached, inFlight := counts[pe].capacity(pe.report)
			if stale || !pe.report.AcceptingWork {
				avail, warmAvail, cached = 0, 0, 0
			}
			hs.Pools = append(hs.Pools, PoolStatus{
				Pool: pe.report.Pool, Scope: pe.report.Scope,
				Repos: append([]string(nil), pe.report.Repos...), Labels: append([]string(nil), pe.report.Labels...),
				AcceptingWork: pe.report.AcceptingWork && !stale, Reason: pe.report.Reason,
				MaxSlots: pe.report.MaxVMs * pe.report.SlotsPerVM, RunningVMs: pe.report.RunningVMs,
				InFlightVMs: pe.report.InFlightVMs, BusySlots: pe.report.BusySlots,
				UnavailableSlots: pe.report.UnavailableSlots, InFlightReservations: inFlight,
				AvailableSlots: avail, WarmAvailableSlots: warmAvail, CacheWarmSlots: cached,
			})
		}
		sort.Slice(hs.Pools, func(i, j int) bool { return hs.Pools[i].Pool < hs.Pools[j].Pool })
		out.Hosts = append(out.Hosts, hs)
	}
	sort.Slice(out.Hosts, func(i, j int) bool { return out.Hosts[i].Host < out.Hosts[j].Host })
	for _, res := range s.reservations {
		out.Reservations = append(out.Reservations, res.toResponse())
	}
	sort.Slice(out.Reservations, func(i, j int) bool { return out.Reservations[i].CreatedAt.Before(out.Reservations[j].CreatedAt) })
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) isStaleLocked(h *hostEntry, now time.Time) bool {
	return h == nil || now.Sub(h.lastHeartbeat) > s.hostTTL
}

func (r *reservation) isUnstarted() bool {
	return r.state == StatePending || r.state == StateProvisioning || r.state == StateReady
}

func (r *reservation) isTerminal() bool {
	return r.state == StateCompleted || r.state == StateExpired || r.state == StateCancelled || r.state == StateFailed
}

func (r *reservation) holdsSlot() bool { return r.cleanupPending || r.isUnstarted() }

type slotCounts struct{ pending, held int }

func (s *Server) slotCountsLocked() map[*poolEntry]slotCounts {
	counts := make(map[*poolEntry]slotCounts)
	for _, r := range s.active {
		if !r.holdsSlot() {
			continue
		}
		h := s.hosts[r.host]
		if h == nil {
			continue
		}
		pool := h.pools[r.pool]
		if pool == nil {
			continue
		}
		c := counts[pool]
		c.held++
		if r.state == StatePending {
			c.pending++
		}
		counts[pool] = c
	}
	return counts
}

func (c slotCounts) capacity(p PoolReport) (available, warm, cached, inFlight int) {
	available = max(0, p.MaxVMs*p.SlotsPerVM-p.BusySlots-p.UnavailableSlots-c.held)
	warm = min(available, max(0, p.WarmIdleSlots-c.pending))
	cached = warm
	if p.WarmCacheSlots != nil {
		cached = min(warm, max(0, *p.WarmCacheSlots-c.pending))
	}
	return available, warm, cached, c.held
}

func (s *Server) sweepActiveLocked(now time.Time) {
	for id, res := range s.active {
		s.expireLocked(id, res, now)
	}
}

func (s *Server) sweepLocked(now time.Time) {
	for id, res := range s.reservations {
		s.expireLocked(id, res, now)
	}
	for name, h := range s.hosts {
		if now.Sub(h.lastHeartbeat) > s.hostTTL+s.retention {
			delete(s.hosts, name)
		}
	}
}

func (s *Server) expireLocked(id string, res *reservation, now time.Time) {
	h := s.hosts[res.host]
	stale := s.isStaleLocked(h, now)
	prevState := res.state
	if (res.state == StateRunning || res.cleanupPending) && (h == nil || now.Sub(h.lastHeartbeat) > s.hostTTL+s.retention || (h.pools[res.pool] == nil && now.Sub(res.updatedAt) > s.retention)) {
		res.state, res.cleanupPending, res.errMsg, res.updatedAt = StateFailed, false, "host or pool disappeared", now
	}
	if stale && res.isUnstarted() {
		s.log.Printf("coordinator: failing reservation %s because host %s is stale", res.id, res.host)
		res.state, res.errMsg, res.cleanupPending, res.updatedAt = StateFailed, "assigned host heartbeat expired", false, now
	}
	if res.isUnstarted() && !now.Before(res.expiresAt) {
		needsCleanup := (res.delivered || res.state != StatePending) && !stale
		s.log.Printf("coordinator: reservation %s expired on %s/%s (cleanup_pending=%v)", res.id, res.host, res.pool, needsCleanup)
		res.state, res.cleanupPending, res.updatedAt = StateExpired, needsCleanup, now
		if needsCleanup {
			s.notifyHostLocked(res.host)
		}
	}
	s.syncActiveLocked(res)
	if res.state != prevState {
		s.notifyResLocked(res.id)
	}
	if res.isTerminal() && !res.cleanupPending && now.Sub(res.updatedAt) > s.retention {
		delete(s.reservations, id)
		if s.byIdempotency[res.idempotencyKey] == id {
			delete(s.byIdempotency, res.idempotencyKey)
		}
		delete(s.usedLabels, res.label)
	}
}

func (s *Server) nextReservationIDLocked() (string, string, error) {
	for range 10 {
		var buf [12]byte
		if _, err := rand.Read(buf[:]); err != nil {
			return "", "", err
		}
		hexStr := hex.EncodeToString(buf[:])
		id, label := "res_"+hexStr, ReservationLabelPrefix+hexStr[:16]
		if s.reservations[id] == nil && !s.usedLabels[label] {
			return id, label, nil
		}
	}
	return "", "", errors.New("could not allocate unique reservation id")
}

func (r *reservation) toResponse() ReservationResponse {
	return ReservationResponse{
		ID: r.id, IdempotencyKey: r.idempotencyKey, State: r.state, Host: r.host, Pool: r.pool,
		Repo: r.repo, Labels: append([]string(nil), r.labels...), Label: r.label,
		RunnerLabels: []string{r.label}, RunnerName: r.runnerName, Error: r.errMsg,
		CreatedAt: r.createdAt, UpdatedAt: r.updatedAt, ExpiresAt: r.expiresAt,
	}
}

func canonicalLabels(labels []string) string {
	seen := map[string]bool{}
	out := make([]string, 0, len(labels))
	for _, l := range labels {
		low := strings.ToLower(l)
		if !seen[low] {
			seen[low] = true
			out = append(out, low)
		}
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

func sanitizeError(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return ' '
		}
		return r
	}, strings.TrimSpace(s))
	if len(s) > maxErrorMessageLen {
		return s[:maxErrorMessageLen]
	}
	return s
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("request body must contain a single JSON object")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, ErrorResponse{Status: code, Error: msg})
}

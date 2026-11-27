package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"
	"time"
)

// monitorAuth accepts only `Authorization: Bearer <CC_MONITOR_TOKEN>`. The token grants
// read access to /api/v1/monitor/* and nothing else: no session, no commands, no output.
// Disabled (404) when no token is configured. Bad tokens are throttled per IP and audited.
func (s *Server) monitorAuth(w http.ResponseWriter, r *http.Request) bool {
	if s.Cfg.MonitorToken == "" {
		writeErr(w, 404, "disabled", "monitor API is not enabled")
		return false
	}
	ip := "m:" + clientIP(r)
	if !s.throttle.Allowed(ip) {
		writeErr(w, 429, "locked", "too many failed attempts")
		return false
	}
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	a, b := sha256.Sum256([]byte(got)), sha256.Sum256([]byte(s.Cfg.MonitorToken))
	if got == "" || subtle.ConstantTimeCompare(a[:], b[:]) != 1 {
		s.throttle.Fail(ip)
		s.M.Inc("cc_monitor_requests_total", "code", "401")
		s.audit(r, "monitor", "monitor.auth_fail", nil)
		w.Header().Set("WWW-Authenticate", `Bearer realm="cc-monitor"`)
		writeErr(w, 401, "unauthorized", "missing or wrong monitor token")
		return false
	}
	s.throttle.Success(ip)
	s.M.Inc("cc_monitor_requests_total", "code", "200")
	return true
}

type guestBrief struct {
	VMID    int    `json:"vmid"`
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Node    string `json:"node"`
	Status  string `json:"status"`
	Updates *int   `json:"updates,omitempty"`
}

// monitorSummary is the read-only status document for the monitoring stack (v1, additive changes only).
func (s *Server) monitorSummary(w http.ResponseWriter, r *http.Request) {
	if !s.monitorAuth(w, r) {
		return
	}
	now := s.Now()
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	checks := map[string]string{}
	ready := true
	if err := s.Store.Ping(ctx); err != nil {
		checks["db"], ready = err.Error(), false
	} else {
		checks["db"] = "ok"
	}
	snap, ierr := s.PVE.Get()
	age := s.PVE.Age()
	if snap == nil || age > 120 {
		msg := "no recent inventory"
		if ierr != nil {
			msg = ierr.Error()
		}
		checks["pve"], ready = msg, false
	} else {
		checks["pve"] = "ok"
	}
	if len(s.Status.URLs) > 0 {
		if err := s.Status.Ping(ctx); err != nil {
			checks["metrics"], ready = err.Error(), false
		} else {
			checks["metrics"] = "ok"
		}
	}

	inv := map[string]any{"age_seconds": age}
	counts := map[string]int{"total": 0, "running": 0, "stopped": 0, "unknown": 0}
	guests := []guestBrief{}
	pending := 0
	if snap != nil {
		s.updMu.RLock()
		for _, g := range snap.Guests {
			counts["total"]++
			counts[g.Status]++
			gb := guestBrief{VMID: g.VMID, Name: g.Name, Kind: g.Kind, Node: g.Node, Status: g.Status}
			if n, ok := s.updates[g.VMID]; ok {
				n := n
				gb.Updates = &n
				pending += n
			}
			guests = append(guests, gb)
		}
		s.updMu.RUnlock()
		inv["via"], inv["quorate"], inv["nodes"], inv["fetched"] = snap.Via, snap.Quorate, snap.Nodes, snap.Fetched
	}
	inv["guests"] = counts

	s.okMu.Lock()
	internal := map[string]int64{}
	for k, v := range s.jobsOK {
		internal[k] = v
	}
	s.okMu.Unlock()

	writeJSON(w, 200, map[string]any{
		"schema":    1,
		"service":   s.Cfg.NodeName,
		"version":   s.Cfg.Version,
		"time":      now.UTC(),
		"ready":     ready,
		"checks":    checks,
		"inventory": inv,
		"guests":    guests,
		"jobs": map[string]any{
			"failed_24h":    s.Store.CountJobs("failed", now.Add(-24*time.Hour)),
			"timeout_24h":   s.Store.CountJobs("timeout", now.Add(-24*time.Hour)),
			"succeeded_24h": s.Store.CountJobs("success", now.Add(-24*time.Hour)),
			"running_now":   s.Store.CountJobs("running", now.Add(-24*time.Hour)),
		},
		"internal_jobs_last_success": internal, // unix seconds; absent until the first run
		"updates_pending":            pending,
		"security": map[string]any{
			"login_failures_1h": s.Store.CountAudit("login.fail", now.Add(-time.Hour)) + s.Store.CountAudit("mfa.fail", now.Add(-time.Hour)),
			"kill_switch":       s.killed(),
		},
	})
}

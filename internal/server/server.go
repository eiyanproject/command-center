// Package server is the HTTP API, WebSocket hub and embedded frontend.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"command-center/internal/actions"
	"command-center/internal/auth"
	"command-center/internal/config"
	"command-center/internal/jobs"
	"command-center/internal/metrics"
	"command-center/internal/pve"
	"command-center/internal/remote"
	"command-center/internal/secret"
	"command-center/internal/status"
	"command-center/internal/store"
	"command-center/internal/web"
)

type Deps struct {
	Cfg    *config.Config
	Store  *store.Store
	Box    *secret.Box
	Lib    *actions.Library
	PVE    *pve.Cache
	Status *status.Reader
	Jobs   *jobs.Manager
	Exec   remote.Executor
	M      *metrics.Registry
	Log    *slog.Logger
	// Now is overridable in tests.
	Now func() time.Time
}

type Server struct {
	Deps
	sess     *auth.Sessions
	throttle *auth.Throttle
	libMu    sync.RWMutex
	updMu    sync.RWMutex
	updates  map[int]int
	okMu     sync.Mutex
	jobsOK   map[string]int64
	termMu   sync.Mutex
	terms    int
	statMu   sync.Mutex
	statAt   time.Time
	statVal  map[int]status.Metrics
	statErr  string
	mux      *http.ServeMux
}

const (
	cookieName  = "cc_session"
	stepUpFor   = 5 * time.Minute
	maxBody     = 256 << 10
	maxTerminal = 3
)

func New(d Deps) *Server {
	if d.Now == nil {
		d.Now = time.Now
	}
	s := &Server{Deps: d,
		sess:     auth.NewSessions(time.Duration(d.Cfg.SessionTTLMin)*time.Minute, time.Duration(d.Cfg.AbsTTLMin)*time.Minute),
		throttle: auth.NewThrottle(),
		updates:  map[int]int{},
		jobsOK:   map[string]int64{},
	}
	s.sess.SetClock(d.Now)
	d.Jobs.Killed = s.killed
	s.routes()
	s.initMetrics()
	return s
}

func (s *Server) killed() bool { return s.Cfg.KillSwitch || s.Store.Setting("kill_switch") == "1" }

func (s *Server) Handler() http.Handler { return s.wrap(s.denyByDefault(s.mux)) }

// ---- helpers ----

type apiErr struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Field   string `json:"field,omitempty"`
	} `json:"error"`
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string, field ...string) {
	var e apiErr
	e.Error.Code, e.Error.Message = code, msg
	if len(field) > 0 {
		e.Error.Field = field[0]
	}
	writeJSON(w, status, e)
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, 400, "bad_json", "request body is not valid JSON")
		return false
	}
	return true
}

func clientIP(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return h
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}

func (s *Server) audit(r *http.Request, user, event string, d map[string]any) {
	if err := s.Store.Audit(store.Audit{User: user, IP: clientIP(r), UA: r.UserAgent(), Event: event, Details: d}); err != nil {
		s.Log.Error("audit write failed", "event", event, "err", err.Error())
	}
	if s.M != nil {
		s.M.Inc("cc_audit_events_total", "event", event)
	}
	// second copy outside the DB: stdout -> syslog -> VictoriaLogs (never secrets)
	s.Log.Info("audit", "event", event, "user", user, "ip", clientIP(r))
}

// ---- middleware ----

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (w *statusRecorder) WriteHeader(c int)           { w.code = c; w.ResponseWriter.WriteHeader(c) }
func (w *statusRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		// Accepted (Semgrep): plain websockets are allowed to this same host only,
		// for the live views when the panel is opened over HTTP on the LAN.
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; "+
			"connect-src 'self' ws://"+r.Host+" wss://"+r.Host+"; frame-ancestors 'none'; base-uri 'none'; form-action 'self'") // nosemgrep: javascript.lang.security.detect-insecure-websocket.detect-insecure-websocket
		start := s.Now()
		rec := &statusRecorder{ResponseWriter: w, code: 200}
		next.ServeHTTP(rec, r)
		route := r.Pattern
		if route == "" {
			route = "unmatched"
		}
		d := s.Now().Sub(start)
		if i := strings.Index(route, " "); i >= 0 {
			route = route[i+1:]
		}
		s.M.Inc("cc_http_requests_total", "route", route, "code", itoa(rec.code))
		s.M.Observe("cc_http_request_duration_seconds", d.Seconds(), "route", route)
		if route != "/healthz" && route != "/readyz" && route != "/metrics" {
			lvl := slog.LevelInfo
			if rec.code >= 500 {
				lvl = slog.LevelError
			}
			s.Log.Log(r.Context(), lvl, "request", "route", route, "method", r.Method, "code", rec.code, "dur_ms", d.Milliseconds())
		}
	})
}

func itoa(i int) string { return strconv.Itoa(i) }

// publicRoutes is the only allowlist of routes reachable without a session
// (key: "METHOD /path"). Each has its own check or is deliberately open:
// monitor/summary uses a bearer token; the ws routes use one-shot tickets.
var publicRoutes = map[string]bool{
	"GET /healthz":                true,
	"GET /readyz":                 true,
	"GET /metrics":                true,
	"GET /api/v1/monitor/summary": true,
	"POST /api/v1/login":          true,
	"POST /api/v1/login/totp":     true,
}

// isPublic reports whether a request may skip the session gate.
func isPublic(r *http.Request) bool {
	p := r.URL.Path
	if publicRoutes[r.Method+" "+p] {
		return true
	}
	if strings.HasPrefix(p, "/ws/") {
		return true // ticket-checked in the handler
	}
	// Static files: anything outside the API namespace.
	return !strings.HasPrefix(p, "/api/") && p != "/api"
}

// denyByDefault answers 401 to any /api/ request without a live session unless
// it is on the allowlist, so a route added without s.authed is still not public.
// authed() remains the per-route check for CSRF, Origin and step-up.
func (s *Server) denyByDefault(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isPublic(r) {
			c, err := r.Cookie(cookieName)
			if err != nil {
				writeErr(w, 401, "unauthenticated", "log in first")
				return
			}
			if _, ok := s.sess.Get(c.Value); !ok {
				writeErr(w, 401, "unauthenticated", "session expired")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// authed requires a session; unsafe methods also need Origin + CSRF token.
// stepUp additionally requires a fresh TOTP step-up.
func (s *Server) authed(stepUp bool, h func(w http.ResponseWriter, r *http.Request, ss *auth.Session)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(cookieName)
		if err != nil {
			writeErr(w, 401, "unauthenticated", "log in first")
			return
		}
		ss, ok := s.sess.Get(c.Value)
		if !ok {
			writeErr(w, 401, "unauthenticated", "session expired")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if o := r.Header.Get("Origin"); o != "" {
				u, err := url.Parse(o)
				if err != nil || u.Host != r.Host {
					writeErr(w, 403, "bad_origin", "cross-origin request refused")
					return
				}
			}
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(ss.CSRF)) != 1 {
				writeErr(w, 403, "bad_csrf", "missing or wrong CSRF token")
				return
			}
		}
		if stepUp && !ss.SteppedUp(s.Now()) {
			writeErr(w, 403, "stepup_required", "enter a fresh authenticator code")
			return
		}
		h(w, r, ss)
	}
}

// ---- routes ----

func (s *Server) routes() {
	m := http.NewServeMux()
	m.HandleFunc("GET /healthz", s.healthz)
	m.HandleFunc("GET /readyz", s.readyz)
	m.HandleFunc("GET /metrics", s.metricsH)
	m.HandleFunc("GET /api/v1/monitor/summary", s.monitorSummary)
	m.HandleFunc("POST /api/v1/login", s.login)
	m.HandleFunc("POST /api/v1/login/totp", s.loginTOTP)
	m.HandleFunc("POST /api/v1/logout", s.authed(false, s.logout))
	m.HandleFunc("GET /api/v1/me", s.authed(false, s.me))
	m.HandleFunc("POST /api/v1/stepup", s.authed(false, s.stepup))
	m.HandleFunc("GET /api/v1/inventory", s.authed(false, s.inventory))
	m.HandleFunc("GET /api/v1/actions", s.authed(false, s.listActions))
	m.HandleFunc("POST /api/v1/actions/{slug}/run", s.authed(false, s.runAction))
	m.HandleFunc("POST /api/v1/power", s.authed(false, s.power))
	m.HandleFunc("POST /api/v1/adhoc", s.authed(true, s.adhoc))
	m.HandleFunc("GET /api/v1/jobs", s.authed(false, s.listJobs))
	m.HandleFunc("GET /api/v1/jobs/{id}", s.authed(false, s.getJob))
	m.HandleFunc("POST /api/v1/jobs/{id}/cancel", s.authed(false, s.cancelJob))
	m.HandleFunc("GET /api/v1/audit", s.authed(false, s.listAudit))
	m.HandleFunc("GET /api/v1/actions.yaml", s.authed(false, s.getActionsYAML))
	m.HandleFunc("PUT /api/v1/actions.yaml", s.authed(true, s.putActionsYAML))
	m.HandleFunc("POST /api/v1/ws-ticket", s.authed(false, s.wsTicket))
	m.HandleFunc("GET /ws/jobs/{id}", s.wsJob)
	m.HandleFunc("GET /ws/terminal", s.wsTerminal)
	m.Handle("GET /", http.FileServerFS(web.FS()))
	s.mux = m
}

// ---- health ----

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]string{"status": "ok", "version": s.Cfg.Version})
}

// readyz: SQLite writable AND >=1 PVE node answered recently -> 200. No metrics
// store answering only makes the status "degraded" (still 200).
func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	checks := map[string]string{}
	ok := true
	if err := s.Store.Ping(ctx); err != nil {
		checks["db"], ok = err.Error(), false
	} else {
		checks["db"] = "ok"
	}
	if _, err := s.PVE.Get(); err != nil || s.PVE.Age() > 120 {
		msg := "no recent inventory"
		if err != nil {
			msg = err.Error()
		}
		checks["pve"], ok = msg, false
	} else {
		checks["pve"] = "ok"
	}
	// Metrics are a warning, not a failure: with monitoring down everything
	// but the live numbers still works (Home falls back to Proxmox's own).
	degraded := false
	if len(s.Status.URLs) > 0 {
		if err := s.Status.Ping(ctx); err != nil {
			checks["metrics"], degraded = err.Error(), true
		} else {
			checks["metrics"] = "ok"
		}
	}
	code, st := 200, "ok"
	if degraded {
		st = "degraded"
	}
	if !ok {
		code, st = 503, "unavailable"
	}
	writeJSON(w, code, map[string]any{"status": st, "version": s.Cfg.Version, "checks": checks})
}

func (s *Server) metricsH(w http.ResponseWriter, r *http.Request) {
	s.M.Set("cc_inventory_age_seconds", s.PVE.Age())
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	s.M.Render(w)
}

func (s *Server) initMetrics() {
	s.M.Set("cc_build_info", 1, "version", s.Cfg.Version, "node", s.Cfg.NodeName)
	s.M.Help("cc_jobs_total", "Finished jobs by action and status")
	s.M.Help("cc_http_requests_total", "HTTP requests by route and status code")
	s.M.Help("cc_inventory_age_seconds", "Seconds since the last good /cluster/resources fetch")
	s.M.Help("cc_job_last_success_timestamp", "Unix time of the last successful run of an internal job")
	s.M.Set("cc_jobs_running", 0)
	s.M.Set("cc_updates_available", 0, "guest", "none")
	s.PVE.OnTick = func(ok bool, snap *pve.Snapshot) {
		if snap != nil {
			for _, n := range snap.Nodes {
				v := 0.0
				if n.Status == "online" {
					v = 1
				}
				s.M.Set("cc_pve_up", v, "node", n.Name)
			}
		}
		if !ok {
			s.M.Inc("cc_inventory_errors_total")
		}
	}
}

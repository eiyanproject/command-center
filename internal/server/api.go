package server

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"command-center/internal/actions"
	"command-center/internal/auth"
	"command-center/internal/jobs"
	"command-center/internal/pve"
	"command-center/internal/status"
	"command-center/internal/store"
)

// ---- auth ----

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var in struct{ Username, Password string }
	if !readJSON(w, r, &in) {
		return
	}
	ip := clientIP(r)
	if !s.throttle.Allowed(ip) || !s.throttle.Allowed("u:"+in.Username) {
		s.audit(r, in.Username, "login.locked", nil)
		writeErr(w, 429, "locked", "too many failed attempts; try again later")
		return
	}
	u, err := s.Store.UserByName(in.Username)
	if err != nil {
		auth.DummyVerify(in.Password) // same cost whether or not the user exists
	}
	if err != nil || !auth.CheckPassword(u.PWHash, in.Password) {
		s.throttle.Fail(ip)
		s.throttle.Fail("u:" + in.Username)
		s.M.Inc("cc_login_failures_total")
		s.audit(r, in.Username, "login.fail", nil)
		writeErr(w, 401, "invalid_credentials", "invalid credentials")
		return
	}
	writeJSON(w, 200, map[string]any{"mfa_required": true, "ticket": s.sess.NewPending(u.Username, u.ID, ip)})
}

// verifyCode checks a TOTP code for the user and burns the step against replay.
func (s *Server) verifyCode(username, code string) bool {
	u, err := s.Store.UserByName(username)
	if err != nil {
		return false
	}
	sec, err := s.Box.Open(u.TOTPEnc)
	if err != nil {
		s.Log.Error("totp secret unreadable", "user", username)
		return false
	}
	step, ok := auth.VerifyTOTP(sec, strings.TrimSpace(code), s.Now())
	if !ok {
		return false
	}
	fresh, err := s.Store.ConsumeTOTPStep(u.ID, step)
	return err == nil && fresh
}

func (s *Server) loginTOTP(w http.ResponseWriter, r *http.Request) {
	var in struct{ Ticket, Code string }
	if !readJSON(w, r, &in) {
		return
	}
	ip := clientIP(r)
	if !s.throttle.Allowed(ip) {
		writeErr(w, 429, "locked", "too many failed attempts; try again later")
		return
	}
	user, uid, ok := s.sess.TakePending(in.Ticket) // one code attempt per password check
	if !ok {
		writeErr(w, 401, "invalid_ticket", "login expired; start again")
		return
	}
	if !s.verifyCode(user, in.Code) {
		s.throttle.Fail(ip)
		s.M.Inc("cc_login_failures_total")
		s.audit(r, user, "mfa.fail", nil)
		writeErr(w, 401, "invalid_code", "invalid code")
		return
	}
	s.throttle.Success(ip)
	ss := s.sess.Create(user, uid, ip)
	// Accepted (Semgrep): Secure is set whenever the request came over HTTPS;
	// plain-HTTP LAN access would lose the cookie if it were always set.
	// nosemgrep: go.lang.security.audit.net.cookie-missing-secure.cookie-missing-secure
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: ss.ID, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: isHTTPS(r), MaxAge: s.Cfg.AbsTTLMin * 60})
	s.audit(r, user, "login.success", nil)
	writeJSON(w, 200, map[string]any{"user": user, "csrf": ss.CSRF})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request, ss *auth.Session) {
	s.sess.Destroy(ss.ID)
	// Accepted (Semgrep): Secure follows the request, as at login.
	// nosemgrep: go.lang.security.audit.net.cookie-missing-secure.cookie-missing-secure
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: isHTTPS(r)})
	s.audit(r, ss.User, "logout", nil)
	w.WriteHeader(204)
}

func (s *Server) me(w http.ResponseWriter, r *http.Request, ss *auth.Session) {
	writeJSON(w, 200, map[string]any{"user": ss.User, "csrf": ss.CSRF, "stepup_until": ss.StepUpTil, "kill_switch": s.killed(), "node": s.Cfg.NodeName, "version": s.Cfg.Version})
}

func (s *Server) stepup(w http.ResponseWriter, r *http.Request, ss *auth.Session) {
	var in struct{ Code string }
	if !readJSON(w, r, &in) {
		return
	}
	if !s.throttle.Allowed(clientIP(r)) {
		writeErr(w, 429, "locked", "too many failed attempts; try again later")
		return
	}
	if !s.verifyCode(ss.User, in.Code) {
		s.throttle.Fail(clientIP(r))
		s.audit(r, ss.User, "mfa.fail", map[string]any{"stepup": true})
		writeErr(w, 401, "invalid_code", "invalid or already-used code (wait for the next one)")
		return
	}
	s.sess.StepUp(ss.ID, stepUpFor)
	s.audit(r, ss.User, "stepup", nil)
	writeJSON(w, 200, map[string]any{"valid_until": s.Now().Add(stepUpFor)})
}

// ---- inventory ----

type guestView struct {
	pve.Guest
	Metrics *status.Metrics `json:"metrics,omitempty"`
}

func (s *Server) liveMetrics(r *http.Request) (map[int]status.Metrics, string) {
	s.statMu.Lock()
	defer s.statMu.Unlock()
	if s.Now().Sub(s.statAt) < 15*time.Second && s.statVal != nil {
		return s.statVal, s.statErr
	}
	if len(s.Status.URLs) == 0 {
		return nil, ""
	}
	v, _, err := s.Status.Guests(r.Context())
	s.statAt = s.Now()
	if err != nil {
		s.statErr = err.Error()
		return s.statVal, s.statErr // keep the last good values
	}
	s.statVal, s.statErr = v, ""
	return v, ""
}

func (s *Server) inventory(w http.ResponseWriter, r *http.Request, ss *auth.Session) {
	snap, err := s.PVE.Get()
	if snap == nil {
		msg := "no inventory yet"
		if err != nil {
			msg = err.Error()
		}
		writeErr(w, 503, "inventory_unavailable", msg)
		return
	}
	mets, merr := s.liveMetrics(r)
	s.updMu.RLock()
	defer s.updMu.RUnlock()
	gv := make([]guestView, 0, len(snap.Guests))
	for _, g := range snap.Guests {
		if n, ok := s.updates[g.VMID]; ok {
			n := n
			g.Updates = &n
		}
		v := guestView{Guest: g}
		if m, ok := mets[g.VMID]; ok {
			m := m
			v.Metrics = &m
		}
		gv = append(gv, v)
	}
	degraded := !snap.Quorate
	for _, n := range snap.Nodes {
		if n.Status != "online" {
			degraded = true
		}
	}
	out := map[string]any{"nodes": snap.Nodes, "guests": gv, "quorate": snap.Quorate, "degraded": degraded,
		"age_seconds": s.PVE.Age(), "via": snap.Via, "node": s.Cfg.NodeName}
	if err != nil {
		out["inventory_error"] = err.Error()
	}
	if merr != "" {
		out["status_error"] = merr
	}
	writeJSON(w, 200, out)
}

// ---- actions ----

func (s *Server) library() *actions.Library {
	s.libMu.RLock()
	defer s.libMu.RUnlock()
	return s.Lib
}

func (s *Server) listActions(w http.ResponseWriter, r *http.Request, ss *auth.Session) {
	writeJSON(w, 200, map[string]any{"actions": s.library().Actions})
}

type runReq struct {
	Targets []string          `json:"targets"`
	Group   string            `json:"group"`
	Params  map[string]string `json:"params"`
	Confirm string            `json:"confirm"`
}

var kindOf = map[string]string{"pct_exec": "pct", "qm_guest": "qm", "host": "host"}

func (s *Server) resolve(t string) (pve.Guest, actions.Target, error) {
	snap, _ := s.PVE.Get()
	if snap == nil {
		return pve.Guest{}, actions.Target{}, fmt.Errorf("inventory not loaded yet")
	}
	for _, n := range snap.Nodes {
		if n.Name == t {
			st := "running"
			if n.Status != "online" {
				st = "unknown"
			}
			g := pve.Guest{Name: n.Name, Node: n.Name, Kind: "node", Status: st}
			return g, actions.Target{Kind: "node", Node: n.Name, Status: st}, nil
		}
	}
	id, err := strconv.Atoi(t)
	if err != nil {
		return pve.Guest{}, actions.Target{}, fmt.Errorf("unknown target %q", t)
	}
	for _, g := range snap.Guests {
		if g.VMID == id {
			return g, actions.Target{Kind: g.Kind, OSFamily: g.OSFamily, Node: g.Node, Status: g.Status, Tags: g.Tags}, nil
		}
	}
	return pve.Guest{}, actions.Target{}, fmt.Errorf("unknown target %q", t)
}

// expand turns a group ("all" | "node:<name>") into the targets an action allows.
func (s *Server) expand(a *actions.Action, group string) ([]string, error) {
	snap, _ := s.PVE.Get()
	if snap == nil {
		return nil, fmt.Errorf("inventory not loaded yet")
	}
	node := ""
	switch {
	case group == "all":
	case strings.HasPrefix(group, "node:"):
		node = strings.TrimPrefix(group, "node:")
	default:
		return nil, fmt.Errorf("unknown group %q (use all or node:<name>)", group)
	}
	out := []string{}
	if a.Executor == "host" {
		for _, n := range snap.Nodes {
			if (node == "" || n.Name == node) && n.Status == "online" {
				out = append(out, n.Name)
			}
		}
		return out, nil
	}
	for _, g := range snap.Guests {
		if node != "" && g.Node != node {
			continue
		}
		if a.Allows(actions.Target{Kind: g.Kind, OSFamily: g.OSFamily, Node: g.Node, Status: g.Status, Tags: g.Tags}) && g.Status == "running" {
			out = append(out, strconv.Itoa(g.VMID))
		}
	}
	return out, nil
}

// checkConfirm enforces the danger level server-side (T8): the UI cannot skip it.
func checkConfirm(danger, confirm string, targets []pve.Guest, slug string) (string, bool) {
	switch danger {
	case "confirm":
		return `send "confirm":"yes"`, confirm == "yes"
	case "type_to_confirm":
		want := slug
		if len(targets) == 1 {
			want = targets[0].Name
		}
		return `type "` + want + `" in "confirm"`, confirm == want
	}
	return "", true
}

func (s *Server) runAction(w http.ResponseWriter, r *http.Request, ss *auth.Session) {
	a, ok := s.library().Get(r.PathValue("slug"))
	if !ok {
		writeErr(w, 404, "no_such_action", "unknown action")
		return
	}
	var in runReq
	if !readJSON(w, r, &in) {
		return
	}
	if in.Group != "" {
		t, err := s.expand(a, in.Group)
		if err != nil {
			writeErr(w, 400, "bad_group", err.Error(), "group")
			return
		}
		in.Targets = t
	}
	if len(in.Targets) == 0 || len(in.Targets) > 40 {
		writeErr(w, 400, "bad_targets", "choose 1-40 targets that match this action", "targets")
		return
	}
	argv, err := a.Render(in.Params)
	if err != nil {
		writeErr(w, 400, "param_invalid", err.Error(), "params")
		return
	}
	gs := []pve.Guest{}
	for _, t := range in.Targets {
		g, tg, err := s.resolve(t)
		if err != nil {
			writeErr(w, 400, "bad_targets", err.Error(), "targets")
			return
		}
		if !a.Allows(tg) {
			writeErr(w, 400, "target_not_allowed", fmt.Sprintf("%s may not run on %s (%s, %s)", a.Slug, g.Name, tg.Kind, tg.OSFamily), "targets")
			return
		}
		gs = append(gs, g)
	}
	if hint, ok := checkConfirm(a.Danger, in.Confirm, gs, a.Slug); !ok {
		writeErr(w, 403, "confirm_required", "confirmation required: "+hint, "confirm")
		return
	}
	if a.Danger == "type_to_confirm" && !ss.SteppedUp(s.Now()) {
		writeErr(w, 403, "stepup_required", "enter a fresh authenticator code")
		return
	}
	id, err := s.Jobs.Start(jobs.Spec{Action: a.Slug, Kind: kindOf[a.Executor], Argv: argv, Timeout: time.Duration(a.Timeout) * time.Second,
		Parallelism: a.Parallelism, Targets: gs, User: ss.User, IP: clientIP(r), UA: r.UserAgent()})
	s.startResult(w, id, err)
}

func (s *Server) startResult(w http.ResponseWriter, id int64, err error) {
	switch err {
	case nil:
		writeJSON(w, 202, map[string]any{"job_id": id})
	case jobs.ErrKillSwitch:
		writeErr(w, 503, "kill_switch", "execution is disabled")
	default:
		writeErr(w, 500, "start_failed", err.Error())
	}
}

func (s *Server) power(w http.ResponseWriter, r *http.Request, ss *auth.Session) {
	var in struct {
		VMID    int    `json:"vmid"`
		Op      string `json:"op"`
		Confirm string `json:"confirm"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	danger := map[string]string{"start": "safe", "shutdown": "confirm", "reboot": "confirm", "stop": "type_to_confirm"}[in.Op]
	if danger == "" {
		writeErr(w, 400, "bad_op", "op must be start, shutdown, reboot or stop", "op")
		return
	}
	g, _, err := s.resolve(strconv.Itoa(in.VMID))
	if err != nil || g.Kind == "node" {
		writeErr(w, 400, "bad_targets", "unknown guest", "vmid")
		return
	}
	if g.Status == "unknown" {
		writeErr(w, 409, "node_unavailable", "the node owning this guest is not reachable")
		return
	}
	if hint, ok := checkConfirm(danger, in.Confirm, []pve.Guest{g}, "power-"+in.Op); !ok {
		writeErr(w, 403, "confirm_required", "confirmation required: "+hint, "confirm")
		return
	}
	if danger == "type_to_confirm" && !ss.SteppedUp(s.Now()) {
		writeErr(w, 403, "stepup_required", "enter a fresh authenticator code")
		return
	}
	id, err := s.Jobs.Start(jobs.Spec{Action: "power-" + in.Op, Power: in.Op, Timeout: 3 * time.Minute, Targets: []pve.Guest{g},
		User: ss.User, IP: clientIP(r), UA: r.UserAgent()})
	s.startResult(w, id, err)
}

func (s *Server) adhoc(w http.ResponseWriter, r *http.Request, ss *auth.Session) {
	var in struct {
		Targets []string `json:"targets"`
		Command string   `json:"command"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Command) == "" || len(in.Command) > 4096 || len(in.Targets) == 0 || len(in.Targets) > 20 {
		writeErr(w, 400, "bad_request", "give a command (max 4096 chars) and 1-20 targets")
		return
	}
	gs := []pve.Guest{}
	kind := ""
	for _, t := range in.Targets {
		g, _, err := s.resolve(t)
		if err != nil {
			writeErr(w, 400, "bad_targets", err.Error(), "targets")
			return
		}
		k := map[string]string{"lxc": "pct", "vm": "qm", "node": "host"}[g.Kind]
		if kind != "" && k != kind {
			writeErr(w, 400, "mixed_targets", "ad-hoc commands need targets of one kind (all LXCs, all VMs or all nodes)")
			return
		}
		kind = k
		gs = append(gs, g)
	}
	id, err := s.Jobs.Start(jobs.Spec{Action: "adhoc", Kind: kind, Argv: []string{"sh", "-c", in.Command}, Timeout: 10 * time.Minute, Parallelism: 3,
		Targets: gs, User: ss.User, IP: clientIP(r), UA: r.UserAgent(), Audit: "job.adhoc"})
	s.startResult(w, id, err)
}

// ---- jobs & audit ----

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request, ss *auth.Session) {
	q := r.URL.Query()
	vmid, _ := strconv.Atoi(q.Get("target"))
	lim, _ := strconv.Atoi(q.Get("limit"))
	js, err := s.Store.ListJobs(store.JobFilter{Status: q.Get("status"), Action: q.Get("action"), VMID: vmid, Limit: lim})
	if err != nil {
		writeErr(w, 500, "db", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"jobs": js})
}

func (s *Server) getJob(w http.ResponseWriter, r *http.Request, ss *auth.Session) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	j, err := s.Store.Job(id)
	if err != nil {
		writeErr(w, 404, "no_such_job", "unknown job")
		return
	}
	out, _ := s.Store.Output(id, 0)
	kids, _ := s.Store.Children(id)
	writeJSON(w, 200, map[string]any{"job": j, "output": out, "children": kids})
}

func (s *Server) cancelJob(w http.ResponseWriter, r *http.Request, ss *auth.Session) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if !s.Jobs.Cancel(id) {
		writeErr(w, 409, "not_running", "job is not running")
		return
	}
	s.audit(r, ss.User, "job.cancel", map[string]any{"job_id": id})
	writeJSON(w, 202, map[string]any{"job_id": id})
}

func (s *Server) listAudit(w http.ResponseWriter, r *http.Request, ss *auth.Session) {
	lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	rows, err := s.Store.ListAudit(lim)
	if err != nil {
		writeErr(w, 500, "db", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"events": rows})
}

// ---- actions.yaml ----

func (s *Server) getActionsYAML(w http.ResponseWriter, r *http.Request, ss *auth.Session) {
	b, err := s.library().Marshal()
	if err != nil {
		writeErr(w, 500, "yaml", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/yaml")
	// Not HTML: served as application/yaml with nosniff (see wrap), so no XSS.
	_, _ = w.Write(b) // nosemgrep: go.lang.security.audit.xss.no-direct-write-to-responsewriter.no-direct-write-to-responsewriter
}

func (s *Server) putActionsYAML(w http.ResponseWriter, r *http.Request, ss *auth.Session) {
	r.Body = http.MaxBytesReader(w, r.Body, 512<<10)
	buf := new(strings.Builder)
	if _, err := ioCopy(buf, r.Body); err != nil {
		writeErr(w, 400, "too_large", "body too large")
		return
	}
	lib, err := actions.Parse([]byte(buf.String()))
	if err != nil {
		writeErr(w, 400, "invalid_actions", err.Error())
		return
	}
	if s.Cfg.ActionsFile != "" {
		if err := writeAtomic(s.Cfg.ActionsFile, []byte(buf.String())); err != nil {
			writeErr(w, 500, "write_failed", err.Error())
			return
		}
	}
	s.libMu.Lock()
	s.Lib = lib
	s.libMu.Unlock()
	s.audit(r, ss.User, "action.update", map[string]any{"count": len(lib.Actions)})
	writeJSON(w, 200, map[string]any{"count": len(lib.Actions)})
}

func writeAtomic(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".actions-*.yaml")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmp.Name(), 0o644)
	return os.Rename(tmp.Name(), path)
}

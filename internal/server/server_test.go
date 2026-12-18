package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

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
)

const testActions = `
- slug: uptime
  name: Uptime
  executor: pct_exec
  command: ["uptime"]
  targets: { running: true }
- slug: restart-service
  name: Restart
  executor: pct_exec
  command: ["systemctl","restart","{{ service }}"]
  danger: confirm
  params: [{name: service, type: string, pattern: '^[a-z0-9.-]+$'}]
- slug: wipe
  name: Wipe
  executor: pct_exec
  command: ["fail"]
  danger: type_to_confirm
- slug: expected-votes
  name: Expected votes 1
  executor: host
  command: ["pvecm","expected","1"]
  danger: type_to_confirm
- slug: boom
  name: Boom
  executor: pct_exec
  command: ["fail"]
`

const totpSecret = "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"

type env struct {
	t    *testing.T
	srv  *Server
	ts   *httptest.Server
	cl   *http.Client
	csrf string
	fake *remote.Fake
	now  time.Time
	cfg  *config.Config
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, _ := secret.LoadOrCreate(filepath.Join(dir, "k"))
	enc, _ := box.Seal(totpSecret)
	hash, _ := auth.HashPassword("a-long-test-password")
	if err := st.CreateUser("me", hash, enc); err != nil {
		t.Fatal(err)
	}
	lib, err := actions.Parse([]byte(testActions))
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := metrics.New()
	demo := pve.NewDemo()
	cache := pve.NewCache(demo)
	_ = cache.Refresh(context.Background())
	fake := &remote.Fake{}
	mgr := jobs.New(st, fake, demo, m, log)
	cfg := &config.Config{SessionTTLMin: 60, AbsTTLMin: 720, NodeName: "cc-test", Version: "test", ActionsFile: filepath.Join(dir, "actions.yaml")}
	e := &env{t: t, fake: fake, now: time.Unix(1_800_000_000, 0), cfg: cfg}
	srv := New(Deps{Cfg: cfg, Store: st, Box: box, Lib: lib, PVE: cache, Status: status.New(nil), Jobs: mgr, Exec: fake, M: m, Log: log,
		Now: func() time.Time { return e.now }})
	e.srv = srv
	e.ts = httptest.NewServer(srv.Handler())
	t.Cleanup(e.ts.Close)
	jar, _ := cookiejar.New(nil)
	e.cl = &http.Client{Jar: jar}
	return e
}

func (e *env) do(method, path string, body any, hdr ...string) (int, map[string]any, []byte) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		if s, ok := body.(string); ok {
			rd = strings.NewReader(s)
		} else {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
	}
	req, _ := http.NewRequest(method, e.ts.URL+path, rd)
	if e.csrf != "" {
		req.Header.Set("X-CSRF-Token", e.csrf)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		if hdr[i+1] == "" {
			req.Header.Del(hdr[i])
		} else {
			req.Header.Set(hdr[i], hdr[i+1])
		}
	}
	resp, err := e.cl.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return resp.StatusCode, m, b
}

// login performs password + TOTP with a code valid at e.now.
func (e *env) login() {
	e.t.Helper()
	code, m, _ := e.do("POST", "/api/v1/login", map[string]string{"username": "me", "password": "a-long-test-password"})
	if code != 200 || m["mfa_required"] != true {
		e.t.Fatalf("login: %d %v", code, m)
	}
	code, m, _ = e.do("POST", "/api/v1/login/totp", map[string]string{"ticket": m["ticket"].(string), "code": auth.CodeAt(totpSecret, e.now)})
	if code != 200 {
		e.t.Fatalf("totp: %d %v", code, m)
	}
	e.csrf = m["csrf"].(string)
}

// stepUp needs a code from a later TOTP step than the one login used.
func (e *env) stepUp() {
	e.t.Helper()
	e.now = e.now.Add(31 * time.Second)
	code, m, _ := e.do("POST", "/api/v1/stepup", map[string]string{"code": auth.CodeAt(totpSecret, e.now)})
	if code != 200 {
		e.t.Fatalf("stepup: %d %v", code, m)
	}
}

func (e *env) waitJob(id float64) map[string]any {
	e.t.Helper()
	e.srv.Jobs.Wait()
	_, m, _ := e.do("GET", "/api/v1/jobs/"+itoa(int(id)), nil)
	return m
}

func TestHealthReadyMetricsNeedNoLogin(t *testing.T) {
	e := newEnv(t)
	if c, m, _ := e.do("GET", "/healthz", nil); c != 200 || m["status"] != "ok" || m["version"] != "test" {
		t.Fatalf("%d %v", c, m)
	}
	if c, m, _ := e.do("GET", "/readyz", nil); c != 200 {
		t.Fatalf("readyz %d %v", c, m)
	}
	c, _, b := e.do("GET", "/metrics", nil)
	if c != 200 || !strings.Contains(string(b), `cc_build_info{`) || !strings.Contains(string(b), `version="test"`) {
		t.Fatalf("metrics: %d\n%s", c, b)
	}
	if !strings.Contains(string(b), "cc_http_requests_total") {
		t.Fatal("RED metrics missing")
	}
}

func TestReadyzFailsWhenInventoryStale(t *testing.T) {
	e := newEnv(t)
	e.srv.PVE = pve.NewCache(&noPVE{}) // never fetched successfully
	if c, m, _ := e.do("GET", "/readyz", nil); c != 503 || m["checks"].(map[string]any)["pve"] == "ok" {
		t.Fatalf("%d %v", c, m)
	}
}

// Monitoring down must not make cc "not ready": everything but the metrics
// still works, and update-lxc.sh would roll back a good binary.
func TestReadyzOKWhenMetricsDown(t *testing.T) {
	e := newEnv(t)
	e.srv.Status = status.New([]string{"http://127.0.0.1:1"})
	c, m, _ := e.do("GET", "/readyz", nil)
	if c != 200 || m["status"] != "degraded" {
		t.Fatalf("%d %v", c, m)
	}
	if got := m["checks"].(map[string]any)["metrics"]; got == "ok" || got == nil {
		t.Fatalf("metrics check should report the failure: %v", m)
	}
}

type noPVE struct{}

func (noPVE) Snapshot(context.Context) (*pve.Snapshot, error)              { return nil, io.EOF }
func (noPVE) Power(context.Context, pve.Guest, string, func(string)) error { return nil }

func TestEverythingElseNeedsLogin(t *testing.T) {
	e := newEnv(t)
	for _, p := range []string{"/api/v1/inventory", "/api/v1/actions", "/api/v1/jobs", "/api/v1/audit", "/api/v1/me", "/api/v1/actions.yaml"} {
		if c, _, _ := e.do("GET", p, nil); c != 401 {
			t.Errorf("GET %s = %d, want 401", p, c)
		}
	}
	for _, p := range []string{"/api/v1/actions/uptime/run", "/api/v1/power", "/api/v1/adhoc", "/api/v1/ws-ticket"} {
		if c, _, _ := e.do("POST", p, "{}"); c != 401 {
			t.Errorf("POST %s = %d, want 401", p, c)
		}
	}
	if c, _, _ := e.do("GET", "/ws/terminal?target=105&ticket=nope", nil); c != 401 {
		t.Errorf("terminal without ticket = %d", c)
	}
}

// AUTH-04: a route nobody wrapped in authed() is still closed when logged out.
func TestUnknownAPIPathDeniedWhenLoggedOut(t *testing.T) {
	e := newEnv(t)
	for _, m := range []string{"GET", "POST", "PUT", "DELETE"} {
		for _, p := range []string{"/api/v1/not-a-route", "/api/", "/api/v2/anything", "/api/v1/jobs/1/new"} {
			var body any
			if m != "GET" {
				body = "{}"
			}
			if c, _, _ := e.do(m, p, body); c != 401 {
				t.Errorf("%s %s = %d, want 401", m, p, c)
			}
		}
	}
	// Public routes stay public.
	if c, _, _ := e.do("GET", "/healthz", nil); c != 200 {
		t.Errorf("healthz = %d", c)
	}
	if c, _, _ := e.do("GET", "/", nil); c != 200 {
		t.Errorf("static / = %d", c)
	}
}

func TestLoginRequiresTOTPAndRejectsReplay(t *testing.T) {
	e := newEnv(t)
	_, m, _ := e.do("POST", "/api/v1/login", map[string]string{"username": "me", "password": "a-long-test-password"})
	tk := m["ticket"].(string)
	if c, _, _ := e.do("GET", "/api/v1/me", nil); c != 401 {
		t.Fatal("password alone must not create a session")
	}
	if c, _, _ := e.do("POST", "/api/v1/login/totp", map[string]string{"ticket": tk, "code": "000000"}); c != 401 {
		t.Fatalf("wrong code accepted")
	}
	if c, _, _ := e.do("POST", "/api/v1/login/totp", map[string]string{"ticket": tk, "code": auth.CodeAt(totpSecret, e.now)}); c != 401 {
		t.Fatal("a ticket allows exactly one code attempt")
	}
	e.login()
	// the same code can't be used again (replay)
	e.cl.Jar, _ = cookiejar.New(nil)
	_, m, _ = e.do("POST", "/api/v1/login", map[string]string{"username": "me", "password": "a-long-test-password"})
	if c, _, _ := e.do("POST", "/api/v1/login/totp", map[string]string{"ticket": m["ticket"].(string), "code": auth.CodeAt(totpSecret, e.now)}); c != 401 {
		t.Fatal("replayed TOTP code accepted")
	}
}

func TestBadPasswordLocksOutAndIsAudited(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 5; i++ {
		if c, _, _ := e.do("POST", "/api/v1/login", map[string]string{"username": "me", "password": "wrong-password-xx"}); c != 401 {
			t.Fatalf("attempt %d = %d", i, c)
		}
	}
	if c, _, _ := e.do("POST", "/api/v1/login", map[string]string{"username": "me", "password": "a-long-test-password"}); c != 429 {
		t.Fatalf("locked account still allowed in: %d", c)
	}
	rows, _ := e.srv.Store.ListAudit(50)
	fails := 0
	for _, r := range rows {
		if r.Event == "login.fail" {
			fails++
		}
	}
	if fails != 5 {
		t.Fatalf("audited %d login.fail, want 5", fails)
	}
	// unknown user gives the same generic answer
	if _, m, _ := e.do("POST", "/api/v1/login", map[string]string{"username": "ghost", "password": "xxxxxxxxxxxxxxxx"}); m == nil {
		t.Fatal("no body")
	}
}

func TestCSRFAndOriginAreEnforced(t *testing.T) {
	e := newEnv(t)
	e.login()
	good := e.csrf
	e.csrf = ""
	if c, m, _ := e.do("POST", "/api/v1/actions/uptime/run", map[string]any{"targets": []string{"105"}}); c != 403 || m["error"].(map[string]any)["code"] != "bad_csrf" {
		t.Fatalf("missing CSRF accepted: %d %v", c, m)
	}
	e.csrf = good
	if c, _, _ := e.do("POST", "/api/v1/actions/uptime/run", map[string]any{"targets": []string{"105"}}, "Origin", "http://evil.example"); c != 403 {
		t.Fatalf("cross-origin accepted: %d", c)
	}
}

func TestRunActionEndToEndAndAudit(t *testing.T) {
	e := newEnv(t)
	e.login()
	c, m, _ := e.do("POST", "/api/v1/actions/uptime/run", map[string]any{"targets": []string{"105"}})
	if c != 202 {
		t.Fatalf("%d %v", c, m)
	}
	j := e.waitJob(m["job_id"].(float64))
	job := j["job"].(map[string]any)
	if job["status"] != "success" || job["exit_code"].(float64) != 0 || job["target_node"] != "pve1" {
		t.Fatalf("%v", job)
	}
	if len(j["output"].([]any)) == 0 {
		t.Fatal("no output stored")
	}
	if len(e.fake.Calls) != 1 || e.fake.Calls[0].Node != "pve1" || e.fake.Calls[0].VMID != 105 || e.fake.Calls[0].Kind != "pct" {
		t.Fatalf("routing: %+v", e.fake.Calls)
	}
	_, a, _ := e.do("GET", "/api/v1/audit", nil)
	evs := a["events"].([]any)
	found := false
	for _, x := range evs {
		if x.(map[string]any)["event"] == "job.run" {
			found = true
		}
	}
	if !found {
		t.Fatalf("job.run not audited: %v", evs)
	}
}

func TestFailingCommandShowsFailedWithExitCode(t *testing.T) {
	e := newEnv(t)
	e.login()
	_, m, _ := e.do("POST", "/api/v1/actions/boom/run", map[string]any{"targets": []string{"105"}})
	job := e.waitJob(m["job_id"].(float64))["job"].(map[string]any)
	if job["status"] != "failed" || job["exit_code"].(float64) != 3 {
		t.Fatalf("%v", job)
	}
}

func TestDangerLevelsAreEnforcedServerSide(t *testing.T) {
	e := newEnv(t)
	e.login()
	body := map[string]any{"targets": []string{"105"}, "params": map[string]string{"service": "nginx"}}
	if c, m, _ := e.do("POST", "/api/v1/actions/restart-service/run", body); c != 403 || m["error"].(map[string]any)["code"] != "confirm_required" {
		t.Fatalf("confirm skipped: %d %v", c, m)
	}
	body["confirm"] = "yes"
	if c, _, _ := e.do("POST", "/api/v1/actions/restart-service/run", body); c != 202 {
		t.Fatalf("confirmed run refused: %d", c)
	}
	// type_to_confirm: must type the hostname AND hold a step-up
	w := map[string]any{"targets": []string{"105"}}
	if c, _, _ := e.do("POST", "/api/v1/actions/wipe/run", w); c != 403 {
		t.Fatal("type_to_confirm without typing")
	}
	w["confirm"] = "wrong"
	if c, _, _ := e.do("POST", "/api/v1/actions/wipe/run", w); c != 403 {
		t.Fatal("wrong name accepted")
	}
	w["confirm"] = "dashboard"
	if c, m, _ := e.do("POST", "/api/v1/actions/wipe/run", w); c != 403 || m["error"].(map[string]any)["code"] != "stepup_required" {
		t.Fatalf("step-up skipped: %d %v", c, m)
	}
	e.stepUp()
	if c, m, _ := e.do("POST", "/api/v1/actions/wipe/run", w); c != 202 {
		t.Fatalf("%d %v", c, m)
	}
}

func TestInjectionAndBadTargetsRejected(t *testing.T) {
	e := newEnv(t)
	e.login()
	for _, svc := range []string{"x; reboot", "$(id)", "a b"} {
		c, _, _ := e.do("POST", "/api/v1/actions/restart-service/run", map[string]any{"targets": []string{"105"}, "confirm": "yes", "params": map[string]string{"service": svc}})
		if c != 400 {
			t.Errorf("service %q = %d", svc, c)
		}
	}
	if c, _, _ := e.do("POST", "/api/v1/actions/uptime/run", map[string]any{"targets": []string{"9999"}}); c != 400 {
		t.Error("unknown vmid")
	}
	if c, m, _ := e.do("POST", "/api/v1/actions/uptime/run", map[string]any{"targets": []string{"109"}}); c != 400 {
		t.Errorf("stopped target allowed by running:true rule: %d %v", c, m)
	}
	if c, _, _ := e.do("POST", "/api/v1/actions/expected-votes/run", map[string]any{"targets": []string{"105"}}); c != 400 {
		t.Error("host action on an LXC must be refused")
	}
	if len(e.fake.Calls) != 0 {
		t.Fatalf("nothing should have run: %+v", e.fake.Calls)
	}
}

func TestGroupFanOutAcrossNodes(t *testing.T) {
	e := newEnv(t)
	e.login()
	c, m, _ := e.do("POST", "/api/v1/actions/uptime/run", map[string]any{"group": "node:pve2"})
	if c != 202 {
		t.Fatalf("%d %v", c, m)
	}
	j := e.waitJob(m["job_id"].(float64))
	kids := j["children"].([]any)
	if len(kids) != 9 || j["job"].(map[string]any)["status"] != "success" {
		t.Fatalf("children=%d parent=%v", len(kids), j["job"])
	}
	for _, c := range e.fake.Calls {
		if c.Node != "pve2" {
			t.Fatalf("ran on wrong node: %+v", c)
		}
	}
	if c, _, _ := e.do("POST", "/api/v1/actions/uptime/run", map[string]any{"group": "bogus"}); c != 400 {
		t.Fatal("bad group")
	}
}

func TestPowerAndAdhocNeedConfirmAndStepUp(t *testing.T) {
	e := newEnv(t)
	e.login()
	if c, _, _ := e.do("POST", "/api/v1/power", map[string]any{"vmid": 105, "op": "destroy"}); c != 400 {
		t.Fatal("destroy must not exist")
	}
	if c, _, _ := e.do("POST", "/api/v1/power", map[string]any{"vmid": 105, "op": "reboot"}); c != 403 {
		t.Fatal("reboot without confirm")
	}
	if c, _, _ := e.do("POST", "/api/v1/power", map[string]any{"vmid": 109, "op": "start"}); c != 202 {
		t.Fatal("start is safe")
	}
	e.srv.Jobs.Wait()
	if c, m, _ := e.do("POST", "/api/v1/adhoc", map[string]any{"targets": []string{"105"}, "command": "uptime"}); c != 403 || m["error"].(map[string]any)["code"] != "stepup_required" {
		t.Fatalf("adhoc without step-up: %d %v", c, m)
	}
	e.stepUp()
	c, m, _ := e.do("POST", "/api/v1/adhoc", map[string]any{"targets": []string{"105"}, "command": "df -h | head -3"})
	if c != 202 {
		t.Fatalf("%d %v", c, m)
	}
	e.srv.Jobs.Wait()
	last := e.fake.Calls[len(e.fake.Calls)-1]
	if strings.Join(last.Argv, "|") != "sh|-c|df -h | head -3" {
		t.Fatalf("%v", last.Argv)
	}
	if c, _, _ := e.do("POST", "/api/v1/adhoc", map[string]any{"targets": []string{"105", "pve1"}, "command": "id"}); c != 400 {
		t.Fatal("mixed LXC+node targets must be refused")
	}
	rows, _ := e.srv.Store.ListAudit(50)
	adhoc := false
	for _, r := range rows {
		if r.Event == "job.adhoc" && r.Details["argv"] != nil {
			adhoc = true
		}
	}
	if !adhoc {
		t.Fatal("ad-hoc command not audited with its text")
	}
}

func TestKillSwitchBlocksEverythingThatExecutes(t *testing.T) {
	e := newEnv(t)
	e.login()
	e.srv.Cfg.KillSwitch = true
	if c, m, _ := e.do("POST", "/api/v1/actions/uptime/run", map[string]any{"targets": []string{"105"}}); c != 503 || m["error"].(map[string]any)["code"] != "kill_switch" {
		t.Fatalf("%d %v", c, m)
	}
	if len(e.fake.Calls) != 0 {
		t.Fatal("executed under kill switch")
	}
}

func TestInventoryDegradedAndNoSecrets(t *testing.T) {
	e := newEnv(t)
	e.login()
	c, m, b := e.do("GET", "/api/v1/inventory", nil)
	if c != 200 || len(m["guests"].([]any)) != 19 || m["degraded"] != false {
		t.Fatalf("%d degraded=%v", c, m["degraded"])
	}
	for _, bad := range []string{"password", "pw_hash", "argon2", "totp", "PVEAPIToken", "BEGIN OPENSSH"} {
		for _, p := range []string{"/api/v1/inventory", "/api/v1/me", "/api/v1/audit", "/api/v1/actions"} {
			_, _, body := e.do("GET", p, nil)
			if strings.Contains(strings.ToLower(string(body)), strings.ToLower(bad)) {
				t.Errorf("%s leaks %q", p, bad)
			}
		}
	}
	_ = b
}

func TestActionsYAMLRoundTripAndValidation(t *testing.T) {
	e := newEnv(t)
	e.login()
	_, _, y := e.do("GET", "/api/v1/actions.yaml", nil)
	if c, _, _ := e.do("PUT", "/api/v1/actions.yaml", string(y), "Content-Type", "application/yaml"); c != 403 {
		t.Fatal("editing needs step-up")
	}
	e.stepUp()
	if c, m, _ := e.do("PUT", "/api/v1/actions.yaml", string(y)); c != 200 || m["count"].(float64) != 5 {
		t.Fatalf("round trip: %d %v", c, m)
	}
	if c, _, _ := e.do("PUT", "/api/v1/actions.yaml", `[{slug: a, name: a, executor: host, command: ["echo","{{ x }}"]}]`); c != 400 {
		t.Fatal("invalid library accepted")
	}
	if _, m, _ := e.do("GET", "/api/v1/actions", nil); len(m["actions"].([]any)) != 5 {
		t.Fatal("bad library replaced the good one")
	}
}

func TestWebSocketJobStreamAndOneTimeTicket(t *testing.T) {
	e := newEnv(t)
	e.fake.Delay = 100 * time.Millisecond
	e.login()
	_, m, _ := e.do("POST", "/api/v1/actions/uptime/run", map[string]any{"targets": []string{"105"}})
	id := int(m["job_id"].(float64))
	_, tk, _ := e.do("POST", "/api/v1/ws-ticket", "{}")
	u := "ws" + strings.TrimPrefix(e.ts.URL, "http") + "/ws/jobs/" + itoa(id) + "?ticket=" + tk["ticket"].(string)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	sawChunk, sawDone := false, false
	for !sawDone {
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("read: %v (chunk=%v)", err, sawChunk)
		}
		var v map[string]any
		_ = json.Unmarshal(b, &v)
		if v["chunk"] != nil {
			sawChunk = true
		}
		if v["done"] == true {
			sawDone = true
			if v["status"] != "success" {
				t.Fatalf("%v", v)
			}
		}
	}
	if !sawChunk {
		t.Fatal("no output chunk before done")
	}
	if _, _, err := websocket.Dial(ctx, u, nil); err == nil {
		t.Fatal("ticket reused")
	}
}

func TestWebSocketRejectsForeignOrigin(t *testing.T) {
	e := newEnv(t)
	e.login()
	_, m, _ := e.do("POST", "/api/v1/actions/uptime/run", map[string]any{"targets": []string{"105"}})
	_, tk, _ := e.do("POST", "/api/v1/ws-ticket", "{}")
	u := "ws" + strings.TrimPrefix(e.ts.URL, "http") + "/ws/jobs/" + itoa(int(m["job_id"].(float64))) + "?ticket=" + tk["ticket"].(string)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {"http://evil.example"}}})
	if err == nil {
		t.Fatal("cross-site websocket hijack accepted (T5)")
	}
}

func TestTerminalNeedsStepUpAndIsAudited(t *testing.T) {
	e := newEnv(t)
	e.login()
	dial := func() (*websocket.Conn, *http.Response, error) {
		_, tk, _ := e.do("POST", "/api/v1/ws-ticket", "{}")
		u := "ws" + strings.TrimPrefix(e.ts.URL, "http") + "/ws/terminal?target=105&ticket=" + tk["ticket"].(string)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		t.Cleanup(cancel)
		return websocket.Dial(ctx, u, nil)
	}
	if _, resp, err := dial(); err == nil || resp == nil || resp.StatusCode != 403 {
		t.Fatalf("terminal without step-up: err=%v", err)
	}
	e.stepUp()
	c, _, err := dial()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageBinary, []byte("ls\n")); err != nil {
		t.Fatal(err)
	}
	_, b, err := c.Read(ctx)
	if err != nil || string(b) != "LS\n" {
		t.Fatalf("echo %q %v", b, err)
	}
	c.Close(websocket.StatusNormalClosure, "bye")
	time.Sleep(300 * time.Millisecond)
	rows, _ := e.srv.Store.ListAudit(50)
	open, closed := false, false
	for _, r := range rows {
		open = open || r.Event == "terminal.open"
		closed = closed || r.Event == "terminal.close"
	}
	if !open || !closed {
		t.Fatalf("terminal events not audited: open=%v close=%v", open, closed)
	}
}

func TestStaticFrontendServedWithSecurityHeaders(t *testing.T) {
	e := newEnv(t)
	req, _ := http.NewRequest("GET", e.ts.URL+"/", nil)
	resp, err := e.cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "script-src 'self'") || resp.Header.Get("X-Frame-Options") != "DENY" {
		t.Fatalf("%d %v", resp.StatusCode, resp.Header)
	}
}

func TestSessionCookieFlags(t *testing.T) {
	e := newEnv(t)
	_, m, _ := e.do("POST", "/api/v1/login", map[string]string{"username": "me", "password": "a-long-test-password"})
	b, _ := json.Marshal(map[string]string{"ticket": m["ticket"].(string), "code": auth.CodeAt(totpSecret, e.now)})
	req, _ := http.NewRequest("POST", e.ts.URL+"/api/v1/login/totp", bytes.NewReader(b))
	req.Header.Set("X-Forwarded-Proto", "https")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	ck := resp.Cookies()
	if len(ck) != 1 || !ck[0].HttpOnly || ck[0].SameSite != http.SameSiteStrictMode || !ck[0].Secure {
		t.Fatalf("cookie flags wrong over https: %+v", ck)
	}
}

func TestUpdateScanParsesCountsAndPrune(t *testing.T) {
	e := newEnv(t)
	if err := e.srv.UpdateScan(context.Background()); err == nil {
		t.Log("fake prints non-numeric output, so a scan error is expected")
	}
	if err := e.srv.Prune(90); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for i := 0; i < 3; i++ {
		e.now = e.now.AddDate(0, 0, 1)
		if err := e.srv.BackupDB(context.Background(), dir, 2); err != nil {
			t.Fatal(err)
		}
	}
	m, _ := filepath.Glob(filepath.Join(dir, "cc-*.db"))
	if len(m) != 2 {
		t.Fatalf("kept %d backups, want 2", len(m))
	}
}

const monToken = "monitor-token-0123456789abcdef"

func (e *env) mon(token string) (int, map[string]any, []byte) {
	e.t.Helper()
	req, _ := http.NewRequest("GET", e.ts.URL+"/api/v1/monitor/summary", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return resp.StatusCode, m, b
}

func TestMonitorAPIDisabledWithoutToken(t *testing.T) {
	e := newEnv(t)
	if c, _, _ := e.mon(monToken); c != 404 {
		t.Fatalf("no token configured must be 404, got %d", c)
	}
}

func TestMonitorAPIRequiresBearerTokenAndIsReadOnly(t *testing.T) {
	e := newEnv(t)
	e.srv.Cfg.MonitorToken = monToken
	if c, _, _ := e.mon(""); c != 401 {
		t.Fatalf("no token: %d", c)
	}
	if c, _, _ := e.mon("wrong-token-0123456789abcdefgh"); c != 401 {
		t.Fatalf("wrong token: %d", c)
	}
	// the monitor token is not a session: it must not open any other API
	req, _ := http.NewRequest("GET", e.ts.URL+"/api/v1/inventory", nil)
	req.Header.Set("Authorization", "Bearer "+monToken)
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 401 {
		t.Fatalf("monitor token opened /inventory: %d", resp.StatusCode)
	}
	if c, _, _ := e.do("POST", "/api/v1/monitor/summary", "{}"); c == 200 {
		t.Fatal("monitor endpoint must be GET only")
	}
	rows, _ := e.srv.Store.ListAudit(20)
	n := 0
	for _, r := range rows {
		if r.Event == "monitor.auth_fail" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("auth failures audited: %d, want 2", n)
	}
}

func TestMonitorAPIThrottlesGuessing(t *testing.T) {
	e := newEnv(t)
	e.srv.Cfg.MonitorToken = monToken
	for i := 0; i < 5; i++ {
		e.mon("bad-token-bad-token-bad-token")
	}
	if c, _, _ := e.mon(monToken); c != 429 {
		t.Fatalf("locked client with the right token still got %d", c)
	}
}

func TestMonitorSummaryContentAndNoSecrets(t *testing.T) {
	e := newEnv(t)
	e.now = time.Now() // the store stamps jobs with the wall clock, so the 24 h window must use it too
	e.srv.Cfg.MonitorToken = monToken
	e.login()
	_, m, _ := e.do("POST", "/api/v1/actions/boom/run", map[string]any{"targets": []string{"105"}})
	e.waitJob(m["job_id"].(float64))
	e.srv.jobOK("db-backup")
	c, s, b := e.mon(monToken)
	if c != 200 || s["schema"].(float64) != 1 || s["ready"] != true || s["service"] != "cc-test" {
		t.Fatalf("%d %s", c, b)
	}
	jobs := s["jobs"].(map[string]any)
	if jobs["failed_24h"].(float64) != 1 {
		t.Fatalf("failed_24h: %v", jobs)
	}
	if s["inventory"].(map[string]any)["guests"].(map[string]any)["total"].(float64) != 19 || len(s["guests"].([]any)) != 19 {
		t.Fatalf("inventory: %v", s["inventory"])
	}
	if s["internal_jobs_last_success"].(map[string]any)["db-backup"] == nil {
		t.Fatal("internal job success missing")
	}
	for _, bad := range []string{"password", "argon2", "totp", "PVEAPIToken", monToken, "ran: "} {
		if strings.Contains(string(b), bad) {
			t.Errorf("summary leaks %q", bad)
		}
	}
}

func TestMonitorSummaryReportsNotReady(t *testing.T) {
	e := newEnv(t)
	e.srv.Cfg.MonitorToken = monToken
	e.srv.PVE = pve.NewCache(&noPVE{})
	c, s, _ := e.mon(monToken)
	if c != 200 || s["ready"] != false {
		t.Fatalf("%d ready=%v (a degraded system must still answer, with ready=false)", c, s["ready"])
	}
}

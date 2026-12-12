package pve

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const resources = `{"data":[
 {"type":"node","node":"pve1","status":"online"},
 {"type":"node","node":"pve2","status":"offline"},
 {"type":"lxc","node":"pve1","vmid":105,"name":"dashboard","status":"running","tags":"os-debian;router"},
 {"type":"lxc","node":"pve2","vmid":113,"name":"library","status":"running"},
 {"type":"qemu","node":"pve2","vmid":101,"name":"nas","status":"running"},
 {"type":"storage","node":"pve1","id":"storage/pve1/local"}]}`

func fakePVE(t *testing.T, quorate int, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	var polls atomic.Int32
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "PVEAPIToken=cc@pve!t=") {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/api2/json/cluster/resources":
			_, _ = w.Write([]byte(resources))
		case r.URL.Path == "/api2/json/cluster/status":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"type": "cluster", "quorate": quorate}}})
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/status/reboot"):
			if quorate == 0 {
				http.Error(w, "cluster not ready - no quorum?", 500)
				return
			}
			_, _ = w.Write([]byte(`{"data":"UPID:pve1:1"}`))
		case strings.Contains(r.URL.Path, "/tasks/"):
			if polls.Add(1) < 2 {
				_, _ = w.Write([]byte(`{"data":{"status":"running"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"status":"stopped","exitstatus":"OK"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
}

func client(t *testing.T, srvs map[string]*httptest.Server, order []string) *Client {
	nodes := map[string]string{}
	for n, s := range srvs {
		nodes[n] = s.URL
	}
	c, err := New(Config{Nodes: nodes, Order: order, TokenID: "cc@pve!t", TokenSec: "s3cret", HTTP: srvs[order[0]].Client(), PollEvery: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSnapshotRoutesAndMarksDeadNodeUnknown(t *testing.T) {
	s := fakePVE(t, 1, nil)
	defer s.Close()
	c := client(t, map[string]*httptest.Server{"pve1": s}, []string{"pve1"})
	c.c.Nodes["pve2"] = s.URL
	snap, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Guests) != 3 {
		t.Fatalf("guests: %+v", snap.Guests)
	}
	by := map[int]Guest{}
	for _, g := range snap.Guests {
		by[g.VMID] = g
	}
	if by[105].Node != "pve1" || by[105].Status != "running" || by[105].OSFamily != "debian" {
		t.Fatalf("105: %+v", by[105])
	}
	if by[113].Status != "unknown" || by[101].Status != "unknown" {
		t.Fatal("guests on the offline node must be unknown, not stopped")
	}
	if by[101].Kind != "vm" || !snap.Quorate {
		t.Fatalf("kind/quorum: %+v %v", by[101], snap.Quorate)
	}
}

func TestSnapshotFallsBackToPeer(t *testing.T) {
	good := fakePVE(t, 1, nil)
	defer good.Close()
	dead := httptest.NewTLSServer(http.NotFoundHandler())
	dead.Close()
	c := client(t, map[string]*httptest.Server{"pve1": good, "pve2": good}, []string{"pve1"})
	c.c.Nodes["pve1"] = dead.URL
	s, err := c.Snapshot(context.Background())
	if err != nil || s.Via != "pve2" {
		t.Fatalf("via=%v err=%v", s, err)
	}
}

func TestPowerWaitsForTaskAndSurfacesQuorumError(t *testing.T) {
	s := fakePVE(t, 1, nil)
	defer s.Close()
	c := client(t, map[string]*httptest.Server{"pve1": s}, []string{"pve1"})
	var logged []string
	err := c.Power(context.Background(), Guest{VMID: 105, Node: "pve1", Kind: "lxc"}, "reboot", func(m string) { logged = append(logged, m) })
	if err != nil || len(logged) != 1 {
		t.Fatalf("err=%v logged=%v", err, logged)
	}
	if err := c.Power(context.Background(), Guest{VMID: 105, Node: "pve1", Kind: "lxc"}, "destroy", func(string) {}); err == nil {
		t.Fatal("destroy must never be allowed")
	}
	nq := fakePVE(t, 0, nil)
	defer nq.Close()
	c2 := client(t, map[string]*httptest.Server{"pve1": nq}, []string{"pve1"})
	err = c2.Power(context.Background(), Guest{VMID: 105, Node: "pve1", Kind: "lxc"}, "reboot", func(string) {})
	if err == nil || !strings.Contains(err.Error(), "no quorum") {
		t.Fatalf("quorum error must be shown verbatim, got %v", err)
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Fatal("token secret leaked in error")
	}
}

func TestCacheKeepsLastGoodSnapshotAndAge(t *testing.T) {
	c := NewCache(&flaky{})
	if c.Age() < 1e8 {
		t.Fatal("age before first fetch must be huge")
	}
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.Refresh(context.Background()); err == nil {
		t.Fatal("second call fails")
	}
	s, err := c.Get()
	if s == nil || err == nil {
		t.Fatal("must keep the old snapshot and report the error")
	}
	if _, ok := c.Guest(1); !ok {
		t.Fatal("guest lookup")
	}
}

type flaky struct{ n int }

func (f *flaky) Snapshot(context.Context) (*Snapshot, error) {
	f.n++
	if f.n > 1 {
		return nil, context.DeadlineExceeded
	}
	return &Snapshot{Guests: []Guest{{VMID: 1}}}, nil
}
func (f *flaky) Power(context.Context, Guest, string, func(string)) error { return nil }

// The OS comes from each LXC's Proxmox config (ostype), read once per guest:
// before this, every untagged guest was called "debian" and Alpine actions had
// no targets.
func TestSnapshotReadsOSTypeFromLXCConfig(t *testing.T) {
	var cfgHits, failing atomic.Int32
	failing.Store(1)
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api2/json/cluster/resources":
			_, _ = w.Write([]byte(`{"data":[
 {"type":"node","node":"pve1","status":"online"},
 {"type":"lxc","node":"pve1","vmid":120,"name":"jellyfin","status":"running"},
 {"type":"lxc","node":"pve1","vmid":121,"name":"web","status":"running"},
 {"type":"lxc","node":"pve1","vmid":122,"name":"flaky","status":"stopped"},
 {"type":"lxc","node":"pve1","vmid":123,"name":"tagged","status":"running","tags":"debian"},
 {"type":"lxc","node":"pve1","vmid":124,"name":"arch","status":"running"},
 {"type":"qemu","node":"pve1","vmid":101,"name":"nas","status":"running"}]}`))
		case "/api2/json/cluster/status":
			_, _ = w.Write([]byte(`{"data":[{"type":"cluster","quorate":1}]}`))
		case "/api2/json/nodes/pve1/lxc/120/config":
			cfgHits.Add(1)
			_, _ = w.Write([]byte(`{"data":{"ostype":"alpine","hostname":"jellyfin"}}`))
		case "/api2/json/nodes/pve1/lxc/121/config":
			cfgHits.Add(1)
			_, _ = w.Write([]byte(`{"data":{"ostype":"ubuntu"}}`))
		case "/api2/json/nodes/pve1/lxc/122/config":
			cfgHits.Add(1)
			if failing.Load() == 1 {
				http.Error(w, "boom", 500)
				return
			}
			_, _ = w.Write([]byte(`{"data":{"ostype":"debian"}}`))
		case "/api2/json/nodes/pve1/lxc/124/config":
			cfgHits.Add(1)
			_, _ = w.Write([]byte(`{"data":{"ostype":"archlinux"}}`))
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	c := client(t, map[string]*httptest.Server{"pve1": s}, []string{"pve1"})
	osOf := func() map[int]string {
		snap, err := c.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		m := map[int]string{}
		for _, g := range snap.Guests {
			m[g.VMID] = g.OSFamily
		}
		return m
	}
	got := osOf()
	want := map[int]string{120: "alpine", 121: "debian", 122: "unknown", 123: "debian", 124: "archlinux", 101: "debian"}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("vmid %d: os %q, want %q", id, got[id], w)
		}
	}
	if n := cfgHits.Load(); n != 4 {
		t.Errorf("config reads on first snapshot: %d, want 4 (tagged guest and VM skipped)", n)
	}
	failing.Store(0)
	got = osOf()
	if got[122] != "debian" {
		t.Errorf("a failed read must be retried: 122 is %q", got[122])
	}
	if n := cfgHits.Load(); n != 5 {
		t.Errorf("config reads after second snapshot: %d, want 5 (only the failed one again)", n)
	}
}

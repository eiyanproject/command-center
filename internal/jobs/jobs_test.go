package jobs

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"command-center/internal/metrics"
	"command-center/internal/pve"
	"command-center/internal/remote"
	"command-center/internal/store"
)

type fakeAPI struct {
	err error
	ops []string
}

func (f *fakeAPI) Snapshot(context.Context) (*pve.Snapshot, error) { return &pve.Snapshot{}, nil }
func (f *fakeAPI) Power(_ context.Context, g pve.Guest, op string, log func(string)) error {
	f.ops = append(f.ops, op)
	log("task UPID:x")
	return f.err
}

func setup(t *testing.T) (*Manager, *remote.Fake, *fakeAPI, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "j.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := &remote.Fake{}
	api := &fakeAPI{}
	return New(st, f, api, metrics.New(), slog.New(slog.NewTextHandler(io.Discard, nil))), f, api, st
}

func guests(n int) []pve.Guest {
	g := []pve.Guest{}
	for i := 0; i < n; i++ {
		g = append(g, pve.Guest{VMID: 100 + i, Name: "g", Node: "pve1", Kind: "lxc", Status: "running"})
	}
	return g
}

func wait(t *testing.T, m *Manager, st *store.Store, id int64) *store.Job {
	t.Helper()
	done := make(chan struct{})
	go func() { m.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("jobs did not finish")
	}
	j, err := st.Job(id)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func TestSuccessStoresOutputAndExitZero(t *testing.T) {
	m, _, _, st := setup(t)
	id, err := m.Start(Spec{Action: "uptime", Kind: "pct", Argv: []string{"uptime"}, Targets: guests(1), User: "me"})
	if err != nil {
		t.Fatal(err)
	}
	j := wait(t, m, st, id)
	if j.Status != "success" || j.ExitCode == nil || *j.ExitCode != 0 {
		t.Fatalf("%+v", j)
	}
	out, _ := st.Output(id, 0)
	if len(out) == 0 || out[0].Chunk != "ran: uptime\n" {
		t.Fatalf("output %+v", out)
	}
}

func TestNonZeroExitIsFailedWithCode(t *testing.T) {
	m, _, _, st := setup(t)
	id, _ := m.Start(Spec{Action: "x", Kind: "pct", Argv: []string{"fail"}, Targets: guests(1), User: "me"})
	j := wait(t, m, st, id)
	if j.Status != "failed" || j.ExitCode == nil || *j.ExitCode != 3 {
		t.Fatalf("%+v", j)
	}
}

func TestUnreachableIsFailedWithErrorLine(t *testing.T) {
	m, _, _, st := setup(t)
	id, _ := m.Start(Spec{Action: "x", Kind: "pct", Argv: []string{"unreachable"}, Targets: guests(1), User: "me"})
	j := wait(t, m, st, id)
	out, _ := st.Output(id, 0)
	last := out[len(out)-1]
	if j.Status != "failed" || last.Stream != "system" {
		t.Fatalf("%+v %+v", j, out)
	}
}

func TestTimeoutAndCancel(t *testing.T) {
	m, _, _, st := setup(t)
	id, _ := m.Start(Spec{Action: "x", Kind: "pct", Argv: []string{"sleep"}, Targets: guests(1), User: "me", Timeout: 50 * time.Millisecond})
	if j := wait(t, m, st, id); j.Status != "timeout" {
		t.Fatalf("want timeout got %s", j.Status)
	}
	id, _ = m.Start(Spec{Action: "x", Kind: "pct", Argv: []string{"sleep"}, Targets: guests(1), User: "me", Timeout: time.Minute})
	time.Sleep(50 * time.Millisecond)
	if !m.Cancel(id) {
		t.Fatal("cancel returned false")
	}
	if j := wait(t, m, st, id); j.Status != "cancelled" {
		t.Fatalf("want cancelled got %s", j.Status)
	}
}

func TestFanOutRespectsParallelismAndParentStatus(t *testing.T) {
	m, f, _, st := setup(t)
	f.Barrier = 2 // two must overlap, or the run stalls: proves parallelism deterministically
	id, err := m.Start(Spec{Action: "upd", Kind: "pct", Argv: []string{"apt"}, Targets: guests(6), Parallelism: 2, User: "me"})
	if err != nil {
		t.Fatal(err)
	}
	p := wait(t, m, st, id)
	if p.Status != "success" {
		t.Fatalf("parent %s", p.Status)
	}
	kids, _ := st.Children(id)
	if len(kids) != 6 {
		t.Fatalf("kids %d", len(kids))
	}
	if f.Peak > 2 || f.Peak < 2 {
		t.Fatalf("peak concurrency %d, want 2", f.Peak)
	}
	// one failing child makes the parent failed
	id, _ = m.Start(Spec{Action: "upd", Kind: "pct", Argv: []string{"fail"}, Targets: guests(2), User: "me"})
	if p := wait(t, m, st, id); p.Status != "failed" {
		t.Fatalf("parent with failing children: %s", p.Status)
	}
}

func TestStoppedTargetIsNotRunSilently(t *testing.T) {
	m, f, _, st := setup(t)
	g := guests(1)
	g[0].Status = "stopped"
	id, _ := m.Start(Spec{Action: "x", Kind: "pct", Argv: []string{"uptime"}, Targets: g, User: "me"})
	j := wait(t, m, st, id)
	if j.Status != "failed" || len(f.Calls) != 0 {
		t.Fatalf("status=%s calls=%d", j.Status, len(f.Calls))
	}
}

func TestPowerUsesAPIAndSurfacesError(t *testing.T) {
	m, f, api, st := setup(t)
	id, _ := m.Start(Spec{Action: "power-reboot", Power: "reboot", Targets: guests(1), User: "me"})
	if j := wait(t, m, st, id); j.Status != "success" || len(f.Calls) != 0 || api.ops[0] != "reboot" {
		t.Fatalf("%+v ops=%v", j, api.ops)
	}
	api.err = io.ErrClosedPipe
	id, _ = m.Start(Spec{Action: "power-reboot", Power: "reboot", Targets: guests(1), User: "me"})
	if j := wait(t, m, st, id); j.Status != "failed" {
		t.Fatalf("%s", j.Status)
	}
}

func TestKillSwitchRefusesAndNothingIsWritten(t *testing.T) {
	m, f, _, st := setup(t)
	m.Killed = func() bool { return true }
	if _, err := m.Start(Spec{Action: "x", Kind: "pct", Argv: []string{"uptime"}, Targets: guests(1), User: "me"}); err != ErrKillSwitch {
		t.Fatalf("err=%v", err)
	}
	l, _ := st.ListJobs(store.JobFilter{})
	if len(l) != 0 || len(f.Calls) != 0 {
		t.Fatal("kill switch must run and record nothing")
	}
}

func TestSubscribeGetsLiveChunksAndDone(t *testing.T) {
	m, f, _, st := setup(t)
	f.Delay = 30 * time.Millisecond
	id, _ := m.Start(Spec{Action: "x", Kind: "pct", Argv: []string{"uptime"}, Targets: guests(1), User: "me"})
	ch, cancel := m.Subscribe(id)
	defer cancel()
	gotChunk, gotDone := false, false
	timeout := time.After(5 * time.Second)
	for !gotDone {
		select {
		case e := <-ch:
			if e.Chunk != "" {
				gotChunk = true
			}
			gotDone = e.Done
		case <-timeout:
			t.Fatal("no done event")
		}
	}
	wait(t, m, st, id)
	if !gotChunk {
		t.Fatal("no live chunk")
	}
}

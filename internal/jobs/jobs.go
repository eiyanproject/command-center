// Package jobs runs actions against targets: one job per target (plus a parent
// job for fan-out), bounded parallelism, timeouts, cancellation, output stored
// and streamed. Only exit code 0 is success (the monitoring project's lesson:
// "it provisioned, it ran, and it did nothing").
package jobs

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"command-center/internal/metrics"
	"command-center/internal/pve"
	"command-center/internal/remote"
	"command-center/internal/store"
)

var (
	ErrKillSwitch = errors.New("execution is disabled (kill switch)")
	ErrNoTargets  = errors.New("no targets")
)

const maxOutput = 4 << 20 // per job

// Event is what subscribers receive for a job.
type Event struct {
	JobID  int64
	Seq    int
	Stream string
	Chunk  string
	Done   bool
	Status string
	Exit   *int
}

type Spec struct {
	Action       string
	Kind         string   // pct | qm | host (ignored for power)
	Argv         []string // rendered
	Power        string   // start|shutdown|reboot|stop: run via the PVE API instead of SSH
	Timeout      time.Duration
	Parallelism  int
	Targets      []pve.Guest
	User, IP, UA string
	Audit        string // audit event name, default job.run
}

type Manager struct {
	St      *store.Store
	Exec    remote.Executor
	API     pve.API
	Metrics *metrics.Registry
	Log     *slog.Logger
	Killed  func() bool

	mu      sync.Mutex
	cancels map[int64]context.CancelFunc
	subs    map[int64]map[chan Event]struct{}
	wg      sync.WaitGroup
	base    context.Context
}

func New(st *store.Store, ex remote.Executor, api pve.API, m *metrics.Registry, log *slog.Logger) *Manager {
	return &Manager{St: st, Exec: ex, API: api, Metrics: m, Log: log, Killed: func() bool { return false },
		cancels: map[int64]context.CancelFunc{}, subs: map[int64]map[chan Event]struct{}{}, base: context.Background()}
}

// SetBase makes every job a child of ctx (server shutdown cancels running jobs).
func (m *Manager) SetBase(ctx context.Context) { m.base = ctx }

// Wait blocks until all started jobs have finished (tests, shutdown).
func (m *Manager) Wait() { m.wg.Wait() }

// ---- pub/sub ----

func (m *Manager) Subscribe(id int64) (<-chan Event, func()) {
	ch := make(chan Event, 512)
	m.mu.Lock()
	if m.subs[id] == nil {
		m.subs[id] = map[chan Event]struct{}{}
	}
	m.subs[id][ch] = struct{}{}
	m.mu.Unlock()
	return ch, func() {
		m.mu.Lock()
		delete(m.subs[id], ch)
		m.mu.Unlock()
	}
}

func (m *Manager) publish(e Event) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for ch := range m.subs[e.JobID] {
		select {
		case ch <- e:
		default: // slow client: it can re-read from the DB by seq
		}
	}
}

// ---- running ----

// Start creates the job(s), returns the id to follow, and runs in the background.
func (m *Manager) Start(s Spec) (int64, error) {
	if m.Killed() {
		return 0, ErrKillSwitch
	}
	if len(s.Targets) == 0 {
		return 0, ErrNoTargets
	}
	if s.Audit == "" {
		s.Audit = "job.run"
	}
	if s.Timeout <= 0 {
		s.Timeout = 5 * time.Minute
	}
	if s.Parallelism <= 0 {
		s.Parallelism = 1
	}
	det := func(g *pve.Guest) map[string]any {
		d := map[string]any{"action": s.Action, "argv": s.Argv}
		if g != nil {
			d["target"] = g.VMID
			d["name"] = g.Name
		}
		if s.Power != "" {
			d["power"] = s.Power
		}
		return d
	}
	a := store.Audit{User: s.User, IP: s.IP, UA: s.UA, Event: s.Audit}
	if len(s.Targets) == 1 {
		g := s.Targets[0]
		j := &store.Job{Action: s.Action, TargetVMID: g.VMID, TargetName: g.Name, TargetNode: g.Node, User: s.User, Argv: s.Argv}
		a.Details = det(&g)
		if err := m.St.CreateJob(j, a); err != nil {
			return 0, err
		}
		ctx, cancel := context.WithCancel(m.base)
		m.setCancel(j.ID, cancel)
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			defer cancel()
			m.runOne(ctx, j, g, s)
		}()
		return j.ID, nil
	}
	// fan-out: parent + children
	parent := &store.Job{Action: s.Action, User: s.User, Argv: s.Argv}
	a.Details = det(nil)
	a.Details["targets"] = len(s.Targets)
	if err := m.St.CreateJob(parent, a); err != nil {
		return 0, err
	}
	children := make([]*store.Job, len(s.Targets))
	for i, g := range s.Targets {
		c := &store.Job{ParentID: &parent.ID, Action: s.Action, TargetVMID: g.VMID, TargetName: g.Name, TargetNode: g.Node, User: s.User, Argv: s.Argv}
		d := det(&g)
		d["parent"] = parent.ID
		if err := m.St.CreateJob(c, store.Audit{User: s.User, IP: s.IP, UA: s.UA, Event: s.Audit + ".target", Details: d}); err != nil {
			return 0, err
		}
		children[i] = c
	}
	pctx, cancel := context.WithCancel(m.base)
	m.setCancel(parent.ID, cancel)
	_ = m.St.MarkRunning(parent.ID)
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer cancel()
		sem := make(chan struct{}, s.Parallelism)
		var cw sync.WaitGroup
		results := make([]string, len(children))
		for i := range children {
			i := i
			sem <- struct{}{}
			if pctx.Err() != nil { // cancelled while queued
				<-sem
				m.finish(children[i], "cancelled", nil)
				results[i] = "cancelled"
				continue
			}
			cctx, ccancel := context.WithCancel(pctx)
			m.setCancel(children[i].ID, ccancel)
			cw.Add(1)
			go func() {
				defer cw.Done()
				defer ccancel()
				defer func() { <-sem }()
				results[i] = m.runOne(cctx, children[i], s.Targets[i], s)
			}()
		}
		cw.Wait()
		final := "success"
		for _, r := range results {
			if r == "cancelled" {
				final = "cancelled"
				break
			}
			if r != "success" {
				final = "failed"
			}
		}
		if pctx.Err() != nil && final == "success" {
			final = "cancelled"
		}
		m.finish(parent, final, nil)
	}()
	return parent.ID, nil
}

func (m *Manager) setCancel(id int64, c context.CancelFunc) {
	m.mu.Lock()
	m.cancels[id] = c
	m.mu.Unlock()
}

// Cancel stops a running job (and, for a parent, all its children).
func (m *Manager) Cancel(id int64) bool {
	m.mu.Lock()
	c, ok := m.cancels[id]
	m.mu.Unlock()
	if ok {
		c()
	}
	return ok
}

func (m *Manager) finish(j *store.Job, status string, exit *int) {
	if err := m.St.Finish(j.ID, status, exit); err != nil {
		m.Log.Error("finish job", "job", j.ID, "err", err.Error())
	}
	m.mu.Lock()
	delete(m.cancels, j.ID)
	m.mu.Unlock()
	m.publish(Event{JobID: j.ID, Done: true, Status: status, Exit: exit})
	if m.Metrics != nil {
		m.Metrics.Inc("cc_jobs_total", "action", j.Action, "status", status)
	}
}

type outWriter struct {
	m    *Manager
	id   int64
	seq  int
	size int
}

func (w *outWriter) write(stream, chunk string) {
	if w.size > maxOutput {
		return
	}
	w.size += len(chunk)
	if w.size > maxOutput {
		chunk = "\n[output truncated at 4 MB]\n"
		stream = "system"
	}
	w.seq++
	if err := w.m.St.AppendOutput(w.id, w.seq, stream, chunk); err != nil {
		w.m.Log.Error("store output", "job", w.id, "err", err.Error())
	}
	w.m.publish(Event{JobID: w.id, Seq: w.seq, Stream: stream, Chunk: chunk})
}

// runOne executes one job and returns its final status.
func (m *Manager) runOne(ctx context.Context, j *store.Job, g pve.Guest, s Spec) string {
	if m.Metrics != nil {
		m.Metrics.Set("cc_jobs_running", float64(m.runningCount(+1)))
		defer func() { m.Metrics.Set("cc_jobs_running", float64(m.runningCount(-1))) }()
	}
	start := time.Now()
	_ = m.St.MarkRunning(j.ID)
	w := &outWriter{m: m, id: j.ID}
	tctx, tcancel := context.WithTimeout(ctx, s.Timeout)
	defer tcancel()

	var exit int
	var err error
	if s.Power != "" {
		err = m.API.Power(tctx, g, s.Power, func(l string) { w.write("system", l+"\n") })
		if err == nil {
			exit = 0
		} else {
			exit = -1
		}
	} else if g.Status == "stopped" && s.Kind != "host" {
		w.write("system", "target is stopped; nothing to run\n")
		exit, err = -1, errors.New("target stopped")
	} else {
		exit, err = m.Exec.Run(tctx, remote.Request{Kind: s.Kind, Node: g.Node, VMID: g.VMID, Argv: s.Argv, Timeout: s.Timeout},
			func(stream string, p []byte) { w.write(stream, string(p)) })
	}

	status := "success"
	var exitp *int
	switch {
	case errors.Is(tctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil:
		status = "timeout"
		w.write("system", "timed out after "+s.Timeout.String()+"\n")
	case ctx.Err() != nil:
		status = "cancelled"
		w.write("system", "cancelled\n")
	case err != nil:
		status = "failed"
		w.write("system", "error: "+strings.TrimSpace(err.Error())+"\n")
	case exit != 0:
		status = "failed"
		e := exit
		exitp = &e
	default:
		e := 0
		exitp = &e
	}
	if exitp == nil && err == nil && status == "failed" {
		e := exit
		exitp = &e
	}
	m.finish(j, status, exitp)
	if m.Metrics != nil {
		m.Metrics.Observe("cc_job_duration_seconds", time.Since(start).Seconds(), "action", j.Action)
	}
	return status
}

var running int
var runMu sync.Mutex

func (m *Manager) runningCount(d int) int {
	runMu.Lock()
	defer runMu.Unlock()
	running += d
	if running < 0 {
		running = 0
	}
	return running
}

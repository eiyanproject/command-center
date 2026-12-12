package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/coder/websocket"

	"command-center/internal/auth"
	"command-center/internal/remote"
)

func ioCopy(dst io.Writer, src io.Reader) (int64, error) { return io.Copy(dst, src) }

func (s *Server) wsTicket(w http.ResponseWriter, r *http.Request, ss *auth.Session) {
	writeJSON(w, 200, map[string]any{"ticket": s.sess.NewTicket(ss.ID)})
}

// wsJob streams a job: stored output first (after ?after=seq), then live chunks, then the final status.
func (s *Server) wsJob(w http.ResponseWriter, r *http.Request) {
	ss, ok := s.sess.UseTicket(r.URL.Query().Get("ticket"))
	if !ok {
		writeErr(w, 401, "bad_ticket", "ticket missing, used or expired")
		return
	}
	_ = ss
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if _, err := s.Store.Job(id); err != nil {
		writeErr(w, 404, "no_such_job", "unknown job")
		return
	}
	c, err := websocket.Accept(w, r, nil) // rejects cross-origin by default (T5)
	if err != nil {
		return
	}
	defer func() { _ = c.CloseNow() }()
	ctx := r.Context()
	after, _ := strconv.Atoi(r.URL.Query().Get("after"))
	ch, cancel := s.Jobs.Subscribe(id) // subscribe before reading, so nothing is missed
	defer cancel()
	send := func(v any) bool {
		b, _ := json.Marshal(v)
		wc, cc := context.WithTimeout(ctx, 10*time.Second)
		defer cc()
		return c.Write(wc, websocket.MessageText, b) == nil
	}
	last := after
	rows, _ := s.Store.Output(id, after)
	for _, o := range rows {
		if !send(o) {
			return
		}
		last = o.Seq
	}
	finalFromDB := func() bool {
		j, err := s.Store.Job(id)
		if err != nil || j.Status == "queued" || j.Status == "running" {
			return false
		}
		more, _ := s.Store.Output(id, last)
		for _, o := range more {
			send(o)
			last = o.Seq
		}
		send(map[string]any{"done": true, "status": j.Status, "exit_code": j.ExitCode})
		return true
	}
	if finalFromDB() {
		c.Close(websocket.StatusNormalClosure, "done")
		return
	}
	tick := time.NewTicker(2 * time.Second) // safety net if an event was dropped
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-ch:
			if e.Done {
				if finalFromDB() {
					c.Close(websocket.StatusNormalClosure, "done")
				}
				return
			}
			if e.Seq <= last {
				continue
			}
			last = e.Seq
			if !send(map[string]any{"seq": e.Seq, "stream": e.Stream, "chunk": e.Chunk}) {
				return
			}
		case <-tick.C:
			if finalFromDB() {
				c.Close(websocket.StatusNormalClosure, "done")
				return
			}
		}
	}
}

const terminalIdle = 15 * time.Minute

// wsTerminal bridges the browser to an SSH PTY: `pct enter <vmid>` or a node shell.
// Needs a ticket, a live step-up, and is audited open/close.
func (s *Server) wsTerminal(w http.ResponseWriter, r *http.Request) {
	ss, ok := s.sess.UseTicket(r.URL.Query().Get("ticket"))
	if !ok {
		writeErr(w, 401, "bad_ticket", "ticket missing, used or expired")
		return
	}
	if !ss.SteppedUp(s.Now()) {
		writeErr(w, 403, "stepup_required", "enter a fresh authenticator code")
		return
	}
	if s.killed() {
		writeErr(w, 503, "kill_switch", "execution is disabled")
		return
	}
	g, _, err := s.resolve(r.URL.Query().Get("target"))
	if err != nil {
		writeErr(w, 400, "bad_targets", err.Error())
		return
	}
	kind := map[string]string{"lxc": "pct", "node": "host"}[g.Kind]
	if kind == "" {
		writeErr(w, 400, "unsupported", "terminal supports LXCs and nodes (VMs need their own SSH)")
		return
	}
	if g.Status != "running" {
		writeErr(w, 409, "not_running", "target is "+g.Status)
		return
	}
	s.termMu.Lock()
	if s.terms >= maxTerminal {
		s.termMu.Unlock()
		writeErr(w, 429, "too_many", "too many open terminals")
		return
	}
	s.terms++
	s.termMu.Unlock()
	defer func() { s.termMu.Lock(); s.terms--; s.termMu.Unlock() }()

	cols, _ := strconv.Atoi(r.URL.Query().Get("cols"))
	rows, _ := strconv.Atoi(r.URL.Query().Get("rows"))
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = c.CloseNow() }()
	c.SetReadLimit(1 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	pty, err := s.Exec.OpenPTY(ctx, remote.Request{Kind: kind, Node: g.Node, VMID: g.VMID}, cols, rows)
	if err != nil {
		c.Close(websocket.StatusInternalError, "cannot open terminal")
		s.Log.Error("terminal open failed", "target", g.Name, "err", err.Error())
		return
	}
	defer pty.Close()
	started := s.Now()
	s.audit(r, ss.User, "terminal.open", map[string]any{"target": g.VMID, "name": g.Name, "node": g.Node})
	defer func() {
		s.audit(r, ss.User, "terminal.close", map[string]any{"target": g.VMID, "name": g.Name, "seconds": int(s.Now().Sub(started).Seconds())})
	}()

	idle := time.AfterFunc(terminalIdle, func() { s.Log.Info("terminal idle timeout", "target", g.Name); cancel(); pty.Close() })
	defer idle.Stop()

	go func() { // PTY -> browser
		buf := make([]byte, 8192)
		for {
			n, err := pty.Read(buf)
			if n > 0 {
				if c.Write(ctx, websocket.MessageBinary, buf[:n]) != nil {
					cancel()
					return
				}
			}
			if err != nil {
				c.Close(websocket.StatusNormalClosure, "session ended")
				cancel()
				return
			}
		}
	}()
	for { // browser -> PTY
		typ, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		idle.Reset(terminalIdle)
		if typ == websocket.MessageBinary {
			if _, err := pty.Write(data); err != nil {
				return
			}
			continue
		}
		var m struct {
			Type       string `json:"type"`
			Cols, Rows int
		}
		if json.Unmarshal(data, &m) == nil && m.Type == "resize" {
			_ = pty.Resize(m.Cols, m.Rows)
		}
	}
}

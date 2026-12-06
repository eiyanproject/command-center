package server

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"command-center/internal/remote"
)

// jobOK records the last success of an internal scheduled job (FUNC-03).
func (s *Server) jobOK(name string) {
	s.M.Set("cc_job_last_success_timestamp", float64(s.Now().Unix()), "job", name)
	s.okMu.Lock()
	s.jobsOK[name] = s.Now().Unix()
	s.okMu.Unlock()
}

// RunInventory refreshes the inventory every 30 s.
func (s *Server) RunInventory(ctx context.Context) { s.PVE.Run(ctx, 30*time.Second) }

// nextAt returns the next local time at hh:mm after now.
func nextAt(now time.Time, hh, mm int) time.Time {
	t := time.Date(now.Year(), now.Month(), now.Day(), hh, mm, 0, 0, now.Location())
	if !t.After(now) {
		t = t.Add(24 * time.Hour)
	}
	return t
}

// daily runs fn every day at hh:mm; failures are logged and leave the success metric stale.
func (s *Server) daily(ctx context.Context, name string, hh, mm int, fn func(context.Context) error) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(nextAt(s.Now(), hh, mm))):
		}
		if err := fn(ctx); err != nil {
			s.Log.Error("scheduled job failed", "job", name, "err", err.Error())
			s.M.Inc("cc_internal_job_failures_total", "job", name)
			continue
		}
		s.jobOK(name)
	}
}

// RunScheduled starts the internal jobs: DB backup 02:30, update scan 03:00, prune 04:10.
func (s *Server) RunScheduled(ctx context.Context, backupDir string, outputDays int) {
	go s.daily(ctx, "db-backup", 2, 30, func(ctx context.Context) error { return s.BackupDB(ctx, backupDir, 7) })
	go s.daily(ctx, "update-scan", 3, 0, s.UpdateScan)
	go s.daily(ctx, "prune", 4, 10, func(context.Context) error { return s.Prune(outputDays) })
}

// BackupDB writes cc-YYYYMMDD.db via VACUUM INTO and keeps the newest `keep` copies.
func (s *Server) BackupDB(ctx context.Context, dir string, keep int) error {
	dst := fmt.Sprintf("%s/cc-%s.db", strings.TrimRight(dir, "/\\"), s.Now().Format("20060102"))
	_ = removeIfExists(dst)
	if err := s.Store.BackupTo(ctx, dst); err != nil {
		return err
	}
	return pruneBackups(dir, keep)
}

func (s *Server) Prune(days int) error {
	n, err := s.Store.PruneOutput(s.Now().AddDate(0, 0, -days))
	if err == nil {
		s.Log.Info("pruned job output", "rows", n, "older_than_days", days)
	}
	return err
}

// UpdateScan counts pending package updates per running LXC with a *simulated* upgrade
// (changes nothing) and publishes cc_updates_available.
func (s *Server) UpdateScan(ctx context.Context) error {
	if s.killed() {
		return nil
	}
	snap, err := s.PVE.Get()
	if snap == nil {
		return fmt.Errorf("no inventory: %v", err)
	}
	failures := 0
	next := map[int]int{}
	for _, g := range snap.Guests {
		if g.Kind != "lxc" || g.Status != "running" || (g.OSFamily != "debian" && g.OSFamily != "alpine") {
			continue // only apt and apk are counted; an unknown OS is not guessed at
		}
		cmd := `apt-get -s upgrade 2>/dev/null | grep -c '^Inst '`
		if g.OSFamily == "alpine" {
			cmd = `apk version -l '<' 2>/dev/null | tail -n +2 | wc -l`
		}
		var out strings.Builder
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		_, rerr := s.Exec.Run(cctx, remote.Request{Kind: "pct", Node: g.Node, VMID: g.VMID, Argv: []string{"sh", "-c", cmd}},
			func(stream string, p []byte) {
				if stream == "stdout" {
					out.Write(p)
				}
			})
		cancel()
		n, perr := strconv.Atoi(strings.TrimSpace(out.String()))
		if rerr != nil || perr != nil { // grep -c exits 1 on zero matches but still prints 0
			if perr != nil {
				failures++
				continue
			}
		}
		next[g.VMID] = n
		s.M.Set("cc_updates_available", float64(n), "guest", g.Name)
	}
	s.updMu.Lock()
	s.updates = next
	s.updMu.Unlock()
	if failures > 0 {
		return fmt.Errorf("%d guests could not be scanned", failures)
	}
	return nil
}

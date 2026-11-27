package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestJobAndAuditAtomic(t *testing.T) {
	s := open(t)
	j := &Job{Action: "uptime", TargetVMID: 105, User: "me", Argv: []string{"uptime"}}
	if err := s.CreateJob(j, Audit{User: "me", IP: "1.2.3.4", Event: "job.run"}); err != nil {
		t.Fatal(err)
	}
	if j.ID == 0 || j.Status != "queued" {
		t.Fatalf("bad job %+v", j)
	}
	a, _ := s.ListAudit(10)
	if len(a) != 1 || a[0].Event != "job.run" || a[0].Details["job_id"] == nil {
		t.Fatalf("audit not written with job: %+v", a)
	}
}

func TestAuditAppendOnly(t *testing.T) {
	s := open(t)
	_ = s.Audit(Audit{User: "me", Event: "login.success"})
	if _, err := s.DB.Exec(`UPDATE audit_event SET event='x'`); err == nil {
		t.Fatal("audit update must be rejected")
	}
	if _, err := s.DB.Exec(`DELETE FROM audit_event`); err == nil {
		t.Fatal("audit delete must be rejected")
	}
}

func TestStatusConstraintAndInterrupted(t *testing.T) {
	s := open(t)
	j := &Job{Action: "a", User: "me", Argv: []string{"x"}}
	_ = s.CreateJob(j, Audit{User: "me", Event: "job.run"})
	_ = s.MarkRunning(j.ID)
	n, err := s.FailInterrupted()
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	got, _ := s.Job(j.ID)
	if got.Status != "failed" {
		t.Fatalf("status %s", got.Status)
	}
	if _, err := s.DB.Exec(`UPDATE job SET status='bogus'`); err == nil {
		t.Fatal("CHECK constraint missing")
	}
}

func TestOutputPruneKeepsMetadata(t *testing.T) {
	s := open(t)
	j := &Job{Action: "a", User: "me", Argv: []string{"x"}}
	_ = s.CreateJob(j, Audit{User: "me", Event: "job.run"})
	_ = s.AppendOutput(j.ID, 1, "stdout", "hello")
	time.Sleep(5 * time.Millisecond)
	n, _ := s.PruneOutput(time.Now().Add(time.Hour))
	if n != 1 {
		t.Fatalf("pruned %d", n)
	}
	if _, err := s.Job(j.ID); err != nil {
		t.Fatal("job metadata must survive prune")
	}
}

func TestBackupAndTOTPReplay(t *testing.T) {
	s := open(t)
	_ = s.CreateUser("me", "h", "e")
	u, _ := s.UserByName("me")
	if ok, _ := s.ConsumeTOTPStep(u.ID, 100); !ok {
		t.Fatal("first use must succeed")
	}
	if ok, _ := s.ConsumeTOTPStep(u.ID, 100); ok {
		t.Fatal("replay must fail")
	}
	dst := filepath.Join(t.TempDir(), "b.db")
	if err := s.BackupTo(context.Background(), dst); err != nil {
		t.Fatal(err)
	}
	b, err := Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err := b.UserByName("me"); err != nil {
		t.Fatal("backup missing user")
	}
}

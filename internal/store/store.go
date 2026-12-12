// Package store is the SQLite layer: users, jobs, job output, audit, settings.
// WAL + foreign keys + busy timeout (REL-07); job state and its audit event are
// written in one transaction.
package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migFS embed.FS

type Store struct{ DB *sql.DB }

func Open(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	s := &Store{db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.DB.Close() }

func (s *Store) migrate() error {
	var cur int
	if err := s.DB.QueryRow(`PRAGMA user_version`).Scan(&cur); err != nil {
		return err
	}
	ents, err := migFS.ReadDir("migrations")
	if err != nil {
		return err
	}
	names := []string{}
	for _, e := range ents {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for i, n := range names {
		v := i + 1
		if v <= cur {
			continue
		}
		b, _ := migFS.ReadFile("migrations/" + n)
		tx, err := s.DB.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(string(b)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %s: %w", n, err)
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version=%d`, v)); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// ---- users ----

type User struct {
	ID           int64
	Username     string
	PWHash       string
	TOTPEnc      string
	TOTPLastStep int64
}

var ErrNotFound = errors.New("not found")

func (s *Store) CreateUser(name, pwHash, totpEnc string) error {
	_, err := s.DB.Exec(`INSERT INTO user(username,pw_hash,totp_enc,created_at) VALUES(?,?,?,?)`, name, pwHash, totpEnc, now())
	return err
}

func (s *Store) UserByName(name string) (*User, error) {
	u := &User{}
	err := s.DB.QueryRow(`SELECT id,username,pw_hash,totp_enc,totp_last_step FROM user WHERE username=?`, name).
		Scan(&u.ID, &u.Username, &u.PWHash, &u.TOTPEnc, &u.TOTPLastStep)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return u, err
}

// ConsumeTOTPStep records a used TOTP step; it fails if step <= the last one (replay).
func (s *Store) ConsumeTOTPStep(userID, step int64) (bool, error) {
	r, err := s.DB.Exec(`UPDATE user SET totp_last_step=? WHERE id=? AND totp_last_step<?`, step, userID, step)
	if err != nil {
		return false, err
	}
	n, _ := r.RowsAffected()
	return n == 1, nil
}

// ---- audit ----

type Audit struct {
	User, IP, UA, Event string
	Details             map[string]any
}

type execer interface {
	Exec(string, ...any) (sql.Result, error)
}

func insertAudit(ex execer, a Audit) error {
	d, _ := json.Marshal(a.Details)
	if a.Details == nil {
		d = []byte("{}")
	}
	_, err := ex.Exec(`INSERT INTO audit_event(ts,username,ip,ua,event,details) VALUES(?,?,?,?,?,?)`, now(), a.User, a.IP, a.UA, a.Event, string(d))
	return err
}

func (s *Store) Audit(a Audit) error { return insertAudit(s.DB, a) }

type AuditRow struct {
	ID      int64          `json:"id"`
	TS      string         `json:"ts"`
	User    string         `json:"user"`
	IP      string         `json:"ip"`
	Event   string         `json:"event"`
	Details map[string]any `json:"details"`
}

func (s *Store) ListAudit(limit int) ([]AuditRow, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.DB.Query(`SELECT id,ts,username,ip,event,details FROM audit_event ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuditRow{}
	for rows.Next() {
		var r AuditRow
		var d string
		if err := rows.Scan(&r.ID, &r.TS, &r.User, &r.IP, &r.Event, &d); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(d), &r.Details)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- jobs ----

type Job struct {
	ID         int64    `json:"id"`
	ParentID   *int64   `json:"parent_id,omitempty"`
	Action     string   `json:"action"`
	TargetVMID int      `json:"target_vmid"`
	TargetName string   `json:"target_name"`
	TargetNode string   `json:"target_node"`
	User       string   `json:"user"`
	Argv       []string `json:"argv"`
	Status     string   `json:"status"`
	ExitCode   *int     `json:"exit_code"`
	CreatedAt  string   `json:"created_at"`
	StartedAt  *string  `json:"started_at"`
	FinishedAt *string  `json:"finished_at"`
	DurationMS *int64   `json:"duration_ms,omitempty"`
}

// CreateJob inserts a queued job and its audit event atomically.
func (s *Store) CreateJob(j *Job, a Audit) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	argv, _ := json.Marshal(j.Argv)
	r, err := tx.Exec(`INSERT INTO job(parent_job_id,action_slug,target_vmid,target_name,target_node,username,rendered_argv,status,created_at)
		VALUES(?,?,?,?,?,?,?,'queued',?)`, j.ParentID, j.Action, j.TargetVMID, j.TargetName, j.TargetNode, j.User, string(argv), now())
	if err != nil {
		return err
	}
	j.ID, _ = r.LastInsertId()
	j.Status = "queued"
	if a.Details == nil {
		a.Details = map[string]any{}
	}
	a.Details["job_id"] = j.ID
	if err := insertAudit(tx, a); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) MarkRunning(id int64) error {
	_, err := s.DB.Exec(`UPDATE job SET status='running', started_at=? WHERE id=?`, now(), id)
	return err
}

// Finish sets the final status and exit code.
func (s *Store) Finish(id int64, status string, exit *int) error {
	_, err := s.DB.Exec(`UPDATE job SET status=?, exit_code=?, finished_at=? WHERE id=?`, status, exit, now(), id)
	return err
}

// FailInterrupted marks jobs left running/queued by a crash (REL-02).
func (s *Store) FailInterrupted() (int64, error) {
	r, err := s.DB.Exec(`UPDATE job SET status='failed', finished_at=? WHERE status IN ('running','queued')`, now())
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}

func (s *Store) AppendOutput(jobID int64, seq int, stream, chunk string) error {
	_, err := s.DB.Exec(`INSERT INTO job_output(job_id,seq,stream,ts,chunk) VALUES(?,?,?,?,?)`, jobID, seq, stream, now(), chunk)
	return err
}

type Chunk struct {
	Seq    int    `json:"seq"`
	Stream string `json:"stream"`
	Chunk  string `json:"chunk"`
}

func (s *Store) Output(jobID int64, afterSeq int) ([]Chunk, error) {
	rows, err := s.DB.Query(`SELECT seq,stream,chunk FROM job_output WHERE job_id=? AND seq>? ORDER BY seq`, jobID, afterSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Chunk{}
	for rows.Next() {
		var c Chunk
		if err := rows.Scan(&c.Seq, &c.Stream, &c.Chunk); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

const jobCols = `id,parent_job_id,action_slug,target_vmid,target_name,target_node,username,rendered_argv,status,exit_code,created_at,started_at,finished_at`

func scanJob(sc interface{ Scan(...any) error }) (*Job, error) {
	j := &Job{}
	var argv string
	var par, ec sql.NullInt64
	var st, fin sql.NullString
	if err := sc.Scan(&j.ID, &par, &j.Action, &j.TargetVMID, &j.TargetName, &j.TargetNode, &j.User, &argv, &j.Status, &ec, &j.CreatedAt, &st, &fin); err != nil {
		return nil, err
	}
	if par.Valid {
		j.ParentID = &par.Int64
	}
	if ec.Valid {
		v := int(ec.Int64)
		j.ExitCode = &v
	}
	if st.Valid {
		j.StartedAt = &st.String
	}
	if fin.Valid {
		j.FinishedAt = &fin.String
	}
	_ = json.Unmarshal([]byte(argv), &j.Argv)
	if st.Valid && fin.Valid {
		a, e1 := time.Parse(time.RFC3339Nano, st.String)
		b, e2 := time.Parse(time.RFC3339Nano, fin.String)
		if e1 == nil && e2 == nil {
			d := b.Sub(a).Milliseconds()
			j.DurationMS = &d
		}
	}
	return j, nil
}

func (s *Store) Job(id int64) (*Job, error) {
	j, err := scanJob(s.DB.QueryRow(`SELECT `+jobCols+` FROM job WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return j, err
}

type JobFilter struct {
	Status, Action string
	VMID           int
	Limit          int
}

func (s *Store) ListJobs(f JobFilter) ([]*Job, error) {
	q := `SELECT ` + jobCols + ` FROM job WHERE 1=1`
	args := []any{}
	if f.Status != "" {
		q += ` AND status=?`
		args = append(args, f.Status)
	}
	if f.Action != "" {
		q += ` AND action_slug=?`
		args = append(args, f.Action)
	}
	if f.VMID != 0 {
		q += ` AND target_vmid=?`
		args = append(args, f.VMID)
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, f.Limit)
	return s.queryJobs(q, args...)
}

func (s *Store) queryJobs(q string, args ...any) ([]*Job, error) {
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Job{}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *Store) Children(parent int64) ([]*Job, error) {
	return s.queryJobs(`SELECT `+jobCols+` FROM job WHERE parent_job_id=? ORDER BY id`, parent)
}

// PruneOutput deletes job output older than the cutoff (DATA-03); metadata stays.
func (s *Store) PruneOutput(olderThan time.Time) (int64, error) {
	r, err := s.DB.Exec(`DELETE FROM job_output WHERE ts < ?`, olderThan.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}

// BackupTo writes a consistent copy (REL-05/07); never a live file copy.
func (s *Store) BackupTo(ctx context.Context, path string) error {
	if strings.ContainsAny(path, "'\x00") {
		return errors.New("bad backup path")
	}
	_, err := s.DB.ExecContext(ctx, `VACUUM INTO ?`, path)
	return err
}

// Ping proves the database is writable (used by /readyz).
func (s *Store) Ping(ctx context.Context) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO setting(key,value) VALUES('_ping',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, now())
	return err
}

func (s *Store) Setting(key string) string {
	var v string
	_ = s.DB.QueryRow(`SELECT value FROM setting WHERE key=?`, key).Scan(&v)
	return v
}

func (s *Store) SetSetting(key, val string) error {
	_, err := s.DB.Exec(`INSERT INTO setting(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, val)
	return err
}

// CountJobs counts top-level jobs (not fan-out children) with a status since t.
func (s *Store) CountJobs(status string, since time.Time) (n int) {
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM job WHERE status=? AND parent_job_id IS NULL AND created_at>=?`, status, since.UTC().Format(time.RFC3339Nano)).Scan(&n)
	return
}

// CountAudit counts audit events of one kind since t.
func (s *Store) CountAudit(event string, since time.Time) (n int) {
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM audit_event WHERE event=? AND ts>=?`, event, since.UTC().Format(time.RFC3339Nano)).Scan(&n)
	return
}

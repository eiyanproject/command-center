CREATE TABLE user (
  id            INTEGER PRIMARY KEY,
  username      TEXT NOT NULL UNIQUE,
  pw_hash       TEXT NOT NULL,
  totp_enc      TEXT NOT NULL,
  totp_last_step INTEGER NOT NULL DEFAULT 0,
  created_at    TEXT NOT NULL
);

CREATE TABLE job (
  id             INTEGER PRIMARY KEY,
  parent_job_id  INTEGER REFERENCES job(id) ON DELETE CASCADE,
  action_slug    TEXT NOT NULL,            -- 'adhoc' for ad-hoc commands
  target_vmid    INTEGER NOT NULL DEFAULT 0,
  target_name    TEXT NOT NULL DEFAULT '',
  target_node    TEXT NOT NULL DEFAULT '',
  username       TEXT NOT NULL,
  rendered_argv  TEXT NOT NULL,            -- JSON array
  status         TEXT NOT NULL CHECK (status IN ('queued','running','success','failed','cancelled','timeout')),
  exit_code      INTEGER,
  created_at     TEXT NOT NULL,
  started_at     TEXT,
  finished_at    TEXT
);
CREATE INDEX job_created ON job(created_at DESC);
CREATE INDEX job_parent ON job(parent_job_id);

CREATE TABLE job_output (
  job_id  INTEGER NOT NULL REFERENCES job(id) ON DELETE CASCADE,
  seq     INTEGER NOT NULL,
  stream  TEXT NOT NULL CHECK (stream IN ('stdout','stderr','system')),
  ts      TEXT NOT NULL,
  chunk   TEXT NOT NULL,
  PRIMARY KEY (job_id, seq)
);

-- append-only: the app has no UPDATE/DELETE path for audit rows, enforced here too
CREATE TABLE audit_event (
  id      INTEGER PRIMARY KEY,
  ts      TEXT NOT NULL,
  username TEXT NOT NULL,
  ip      TEXT NOT NULL,
  ua      TEXT NOT NULL DEFAULT '',
  event   TEXT NOT NULL,
  details TEXT NOT NULL DEFAULT '{}'
);
CREATE TRIGGER audit_no_update BEFORE UPDATE ON audit_event BEGIN SELECT RAISE(ABORT,'audit_event is append-only'); END;
CREATE TRIGGER audit_no_delete BEFORE DELETE ON audit_event BEGIN SELECT RAISE(ABORT,'audit_event is append-only'); END;

CREATE TABLE setting (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

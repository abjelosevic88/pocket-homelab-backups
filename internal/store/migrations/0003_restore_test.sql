-- The weekly restore test: Pocket Core's database and one other app's
-- (taken in turn) come out of the newest backup into a throwaway folder and
-- are checked. status = running | passed | warning | failed | cancelled.
-- results = JSON list, one per database: what was tested and how it went.
CREATE TABLE drills (
  id          INTEGER PRIMARY KEY,
  run_id      INTEGER REFERENCES runs(id) ON DELETE SET NULL,
  trigger     TEXT NOT NULL DEFAULT 'manual',
  status      TEXT NOT NULL DEFAULT 'running',
  started_at  TEXT NOT NULL,
  finished_at TEXT NOT NULL DEFAULT '',
  results     TEXT NOT NULL DEFAULT '[]',
  error       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX drills_started ON drills(started_at);

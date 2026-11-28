package store

import (
	"context"
	"database/sql"
	"errors"
)

// Drill is one restore test: databases taken out of the newest backup into
// a throwaway folder and checked.
type Drill struct {
	ID         int64         `json:"id"`
	RunID      *int64        `json:"run_id"`
	Trigger    string        `json:"trigger"` // schedule | manual
	Status     string        `json:"status"`  // running | passed | warning | failed | cancelled
	StartedAt  string        `json:"started_at"`
	FinishedAt string        `json:"finished_at"`
	Results    []DrillResult `json:"results"`
	Error      string        `json:"error"`
}

// DrillResult is how one database did.
type DrillResult struct {
	SourceID     int64        `json:"source_id"`
	Name         string       `json:"name"`
	Role         string       `json:"role"` // core | app
	JobID        int64        `json:"job_id,omitempty"`
	JobName      string       `json:"job_name,omitempty"`
	RepositoryID int64        `json:"repository_id,omitempty"`
	Repository   string       `json:"repository,omitempty"`
	Snapshot     string       `json:"snapshot,omitempty"`
	SnapshotTime string       `json:"snapshot_time,omitempty"`
	Size         int64        `json:"size"`
	Tables       int          `json:"tables"`
	Status       string       `json:"status"` // passed | warning | failed
	Reason       string       `json:"reason"`
	Checks       []DrillCheck `json:"checks"`
}

// DrillCheck is one thing looked at: restore, opens, damage, app start.
type DrillCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"` // ok | warning | failed | skipped
	Detail string `json:"detail,omitempty"`
}

const drillCols = `id, run_id, trigger, status, started_at, finished_at, results, error`

func scanDrill(row interface{ Scan(...any) error }) (*Drill, error) {
	var d Drill
	var run sql.NullInt64
	var results string
	if err := row.Scan(&d.ID, &run, &d.Trigger, &d.Status, &d.StartedAt, &d.FinishedAt, &results, &d.Error); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if run.Valid {
		d.RunID = &run.Int64
	}
	d.Results = []DrillResult{}
	fromJSON(results, &d.Results)
	return &d, nil
}

// CreateDrill records a restore test that is starting.
func (s *Store) CreateDrill(ctx context.Context, d *Drill) error {
	if d.StartedAt == "" {
		d.StartedAt = Now()
	}
	if d.Status == "" {
		d.Status = "running"
	}
	if d.Results == nil {
		d.Results = []DrillResult{}
	}
	res, err := s.DB.ExecContext(ctx, `INSERT INTO drills (run_id, trigger, status, started_at, results) VALUES (?, ?, ?, ?, ?)`,
		nullID(d.RunID), d.Trigger, d.Status, d.StartedAt, toJSON(d.Results))
	if err != nil {
		return err
	}
	d.ID, _ = res.LastInsertId()
	return nil
}

// UpdateDrill stores a restore test's progress or outcome.
func (s *Store) UpdateDrill(ctx context.Context, d *Drill) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE drills SET status = ?, finished_at = ?, results = ?, error = ? WHERE id = ?`,
		d.Status, d.FinishedAt, toJSON(d.Results), d.Error, d.ID)
	return err
}

// ListDrills returns the newest restore tests first.
func (s *Store) ListDrills(ctx context.Context, limit int) ([]Drill, error) {
	if limit <= 0 || limit > 100 {
		limit = 10
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT `+drillCols+` FROM drills ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Drill{}
	for rows.Next() {
		d, err := scanDrill(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// LastDrill returns the newest finished restore test.
func (s *Store) LastDrill(ctx context.Context) (*Drill, error) {
	return scanDrill(s.DB.QueryRowContext(ctx, `SELECT `+drillCols+` FROM drills WHERE status <> 'running' ORDER BY id DESC LIMIT 1`))
}

// AbandonRunningDrills marks restore tests cut short by a restart.
func (s *Store) AbandonRunningDrills(ctx context.Context) {
	_, _ = s.DB.ExecContext(ctx, `UPDATE drills SET status = 'cancelled', error = 'the app restarted while this was running', finished_at = ? WHERE status = 'running'`, Now())
}

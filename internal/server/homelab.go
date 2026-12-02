package server

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
)

// Server-wide reads for admins (docs/homelab.md in pocket-homelab-core):
// GET /api/v1/pocket/homelab?since=YYYY-MM-DD answers Pocket Insights with
// the box's backup numbers per UTC day and backup job. Only counts, sizes,
// durations, job and source names leave: never a path, a file name, an
// error message, a log line, a repository or remote, or a person.
//
// What counts: runs of kind backup and pull (cloud pulls) that have ended.
// Checks, prunes, one-source try-outs and restore-test runs are not backup
// runs. "failed" and "warning" (some sources failed) both count as
// backup_failed; a cancelled run counts as a run, not a failure. A failed
// restore test is an event only (it is not a backup run).
//
// target: runs are per job, so a row is about a job. A source's target is
// the Pocket app it belongs to (project "pocket-money", or a name like
// "Pocket Money" → "money"; "pocket-core" → "core"), "box" for host
// commands (/etc, package lists), else "". A job whose sources all share
// one target has that target; one that mixes several is the whole box
// ("box"); a job without sources goes by its name ("Pocket Clips (NAS
// only)" → "clips") or "".

const homelabMaxEvents = 2000

var homelabMetrics = map[string]string{
	"backup_runs":    "Backup runs",
	"backup_failed":  "Backup runs that failed or partly failed",
	"backup_bytes":   "Bytes the backups added",
	"backup_seconds": "Seconds the backups took",
}

type homelabReport struct {
	SchemaVersion string            `json:"schema_version"`
	App           string            `json:"app"`
	Complete      bool              `json:"complete"`
	Since         string            `json:"since"`
	Until         string            `json:"until"`
	GeneratedAt   string            `json:"generated_at"`
	Metrics       map[string]string `json:"metrics"`
	Days          []homelabDay      `json:"days"`
	Events        []homelabEvent    `json:"events"`
}

type homelabDay struct {
	Day    string  `json:"day"`
	Target string  `json:"target"`
	Name   string  `json:"name"`
	Metric string  `json:"metric"`
	Value  float64 `json:"value"`
}

type homelabEvent struct {
	At     string  `json:"at"`
	Target string  `json:"target"`
	Name   string  `json:"name"`
	Kind   string  `json:"kind"`
	Value  float64 `json:"value"`
	Detail string  `json:"detail"`
	URL    string  `json:"url"`
}

// homelabAdmin: through a link, Core's role for the person (introspection);
// otherwise this app's own account.
func homelabAdmin(ctx context.Context) bool {
	if in, _ := ctx.Value(linkKey).(*core.Introspection); in != nil {
		return in.User != nil && in.User.Role == "admin"
	}
	u := userFrom(ctx)
	return u != nil && u.Role == "admin"
}

func (s *Server) handleHomelab(w http.ResponseWriter, r *http.Request) {
	if !homelabAdmin(r.Context()) {
		writeErr(w, http.StatusForbidden, "admins only")
		return
	}
	now := time.Now().UTC()
	since := now.AddDate(0, 0, -90)
	if v := strings.TrimSpace(r.URL.Query().Get("since")); v != "" {
		t, err := time.Parse("2006-01-02", v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "since: YYYY-MM-DD")
			return
		}
		since = t
	}
	if min := now.AddDate(0, 0, -400); since.Before(min) {
		since = min
	}
	out, err := s.homelab(r.Context(), since.Format("2006-01-02"), now)
	if err != nil {
		s.fail(w, err, "homelab")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) homelab(ctx context.Context, sinceDay string, now time.Time) (*homelabReport, error) {
	out := &homelabReport{
		SchemaVersion: "1", App: "backups", Complete: true,
		Since: sinceDay, Until: now.Format("2006-01-02"), GeneratedAt: now.Format(time.RFC3339),
		Metrics: homelabMetrics, Days: []homelabDay{}, Events: []homelabEvent{},
	}
	srcTargets, jobTargets, err := s.homelabTargets(ctx)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(s.cfg.BaseURL, "/")

	type key struct{ day, target, name string }
	type sums struct{ runs, failed, bytes, ms float64 }
	agg := map[key]*sums{}
	var events []homelabEvent

	rows, err := s.store.DB.QueryContext(ctx, `SELECT r.id, r.job_id, COALESCE(j.name, r.title), r.status, r.started_at, r.duration_ms, r.bytes_added
		FROM runs r LEFT JOIN jobs j ON j.id = r.job_id
		WHERE r.kind IN ('backup', 'pull') AND r.status <> 'running' AND r.started_at >= ?`, sinceDay)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, ms, added int64
		var job *int64
		var name, status, started string
		if err := rows.Scan(&id, &job, &name, &status, &started, &ms, &added); err != nil {
			return nil, err
		}
		t, err := time.Parse(time.RFC3339Nano, started)
		if err != nil {
			continue
		}
		t = t.UTC()
		target := nameTarget(name)
		if job != nil {
			if jt, ok := jobTargets[*job]; ok {
				target = jt
			}
		}
		k := key{t.Format("2006-01-02"), target, name}
		a := agg[k]
		if a == nil {
			a = &sums{}
			agg[k] = a
		}
		a.runs++
		a.bytes += float64(added)
		a.ms += float64(ms)
		if status == "failed" || status == "warning" {
			a.failed++
			detail := "failed"
			if status == "warning" {
				detail = "partly failed"
			}
			url := ""
			if base != "" {
				url = base + "/runs/" + strconv.FormatInt(id, 10)
			}
			events = append(events, homelabEvent{At: t.Format(time.RFC3339), Target: target, Name: name, Kind: "backup_failed", Value: 1, Detail: detail, URL: url})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()

	// failed restore tests: one event per database that did not come back
	drows, err := s.store.DB.QueryContext(ctx, `SELECT started_at, results FROM drills WHERE status = 'failed' AND started_at >= ?`, sinceDay)
	if err != nil {
		return nil, err
	}
	defer drows.Close()
	for drows.Next() {
		var started, results string
		if err := drows.Scan(&started, &results); err != nil {
			return nil, err
		}
		t, err := time.Parse(time.RFC3339Nano, started)
		if err != nil {
			continue
		}
		at := t.UTC().Format(time.RFC3339)
		url := ""
		if base != "" {
			url = base + "/restore"
		}
		var res []struct {
			SourceID int64  `json:"source_id"`
			Name     string `json:"name"`
			Status   string `json:"status"`
		}
		_ = json.Unmarshal([]byte(results), &res)
		n := 0
		for _, x := range res {
			if x.Status != "failed" {
				continue
			}
			target, ok := srcTargets[x.SourceID]
			if !ok {
				target = nameTarget(x.Name)
			}
			events = append(events, homelabEvent{At: at, Target: target, Name: x.Name, Kind: "backup_failed", Value: 1, Detail: "restore test failed", URL: url})
			n++
		}
		if n == 0 {
			events = append(events, homelabEvent{At: at, Target: "", Name: "Restore test", Kind: "backup_failed", Value: 1, Detail: "restore test failed", URL: url})
		}
	}
	if err := drows.Err(); err != nil {
		return nil, err
	}

	for k, a := range agg {
		for _, m := range []struct {
			metric string
			v      float64
		}{{"backup_runs", a.runs}, {"backup_failed", a.failed}, {"backup_bytes", a.bytes}, {"backup_seconds", math.Round(a.ms / 1000)}} {
			if m.v != 0 {
				out.Days = append(out.Days, homelabDay{Day: k.day, Target: k.target, Name: k.name, Metric: m.metric, Value: m.v})
			}
		}
	}
	sort.Slice(out.Days, func(i, j int) bool {
		a, b := out.Days[i], out.Days[j]
		if a.Day != b.Day {
			return a.Day < b.Day
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Metric < b.Metric
	})
	sort.SliceStable(events, func(i, j int) bool { return events[i].At > events[j].At })
	if len(events) > homelabMaxEvents {
		events = events[:homelabMaxEvents]
		out.Complete = false
	}
	out.Events = append(out.Events, events...)
	return out, nil
}

// homelabTargets works out the target of every source and every job.
func (s *Server) homelabTargets(ctx context.Context) (map[int64]string, map[int64]string, error) {
	srcs := map[int64]string{}
	rows, err := s.store.DB.QueryContext(ctx, `SELECT id, kind, project, name FROM sources`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var kind, project, name string
		if err := rows.Scan(&id, &kind, &project, &name); err != nil {
			return nil, nil, err
		}
		srcs[id] = sourceTarget(kind, project, name)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows.Close()

	jobs := map[int64]string{}
	seen := map[int64]map[string]bool{}
	jrows, err := s.store.DB.QueryContext(ctx, `SELECT j.id, j.name, js.source_id FROM jobs j LEFT JOIN job_sources js ON js.job_id = j.id`)
	if err != nil {
		return nil, nil, err
	}
	defer jrows.Close()
	names := map[int64]string{}
	for jrows.Next() {
		var id int64
		var name string
		var src *int64
		if err := jrows.Scan(&id, &name, &src); err != nil {
			return nil, nil, err
		}
		names[id] = name
		if seen[id] == nil {
			seen[id] = map[string]bool{}
		}
		if src != nil {
			seen[id][srcs[*src]] = true
		}
	}
	if err := jrows.Err(); err != nil {
		return nil, nil, err
	}
	for id, ts := range seen {
		switch len(ts) {
		case 0:
			jobs[id] = nameTarget(names[id])
		case 1:
			for t := range ts {
				jobs[id] = t
			}
		default:
			jobs[id] = "box"
		}
	}
	return srcs, jobs, nil
}

// sourceTarget: host commands are the box; "pocket-<slug>" projects and
// "Pocket <Name>" sources are that app; anything else is unknown ("").
func sourceTarget(kind, project, name string) string {
	if kind == "host_command" {
		return "box"
	}
	if p := strings.ToLower(strings.TrimSpace(project)); strings.HasPrefix(p, "pocket-") && len(p) > len("pocket-") {
		return p[len("pocket-"):]
	}
	return nameTarget(name)
}

// nameTarget: "Pocket Money" → "money", "Pocket Clips (NAS only)" →
// "clips"; anything not named after a Pocket app → "".
func nameTarget(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if !strings.HasPrefix(n, "pocket ") {
		return ""
	}
	n = n[len("pocket "):]
	if i := strings.IndexAny(n, "(—–-·:,"); i >= 0 {
		n = n[:i]
	}
	n = strings.ReplaceAll(strings.TrimSpace(n), " ", "")
	if n == "" {
		return ""
	}
	for _, c := range n {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return ""
		}
	}
	return n
}

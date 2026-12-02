package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abjelosevic88/pocket-homelab-backups/internal/config"
	"github.com/abjelosevic88/pocket-homelab-backups/internal/store"
	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
)

// newHomelabHarness: a Pocket Core that vouches for pcx_<who>_<scopes> from
// Pocket Insights; <who>@example.com is an admin of Core when who is
// "owner", a member otherwise ("demoted" is still an admin here, locally).
func newHomelabHarness(t *testing.T) (*harness, *Server, func() map[string]any) {
	t.Helper()
	scopes := map[string]string{
		"homelab": scopeHomelab,
		"move":    "move:export",
		"day":     core.ScopeDay,
		"widget":  core.ScopeWidget,
		"read":    "backups:read",
		"jobs":    "jobs:read",
		"both":    scopeHomelab + " backups:read",
	}
	var mu sync.Mutex
	var manifest map[string]any
	fc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/apps/register":
			var m map[string]any
			_ = json.NewDecoder(r.Body).Decode(&m)
			mu.Lock()
			manifest = m
			mu.Unlock()
			io.WriteString(w, `{}`)
		case "/api/v1/auth/introspect":
			var in struct{ Token string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			parts := strings.Split(in.Token, "_")
			if len(parts) != 3 || parts[0] != "pcx" || scopes[parts[2]] == "" {
				io.WriteString(w, `{"active":false}`)
				return
			}
			email := parts[1] + "@example.com"
			role := "member"
			if parts[1] == "owner" {
				role = "admin"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "kind": "delegated", "audience": "backups", "scope": scopes[parts[2]],
				"user": map[string]any{"id": 1, "sub": email, "email": email, "name": parts[1], "role": role},
				"app":  map[string]any{"id": 9, "slug": "insights", "name": "Pocket Insights"}})
		default:
			io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(fc.Close)
	h, s := newHarnessWith(t, func(c *config.Config) {
		c.CoreURL, c.CoreRegistrationKey, c.BaseURL = fc.URL, "key", "https://backups.example.org"
	})
	return h, s, func() map[string]any {
		for i := 0; i < 100; i++ {
			mu.Lock()
			m := manifest
			mu.Unlock()
			if m != nil {
				return m
			}
			time.Sleep(20 * time.Millisecond)
		}
		return nil
	}
}

func TestHomelab(t *testing.T) {
	h, s, manifest := newHomelabHarness(t)
	ctx := context.Background()
	adminTok := h.user(s, "owner@example.com", "admin")
	memberTok := h.user(s, "member@example.com", "member")
	h.user(s, "demoted@example.com", "admin") // an admin here, a member in Core

	src := func(name, kind, project string) int64 {
		x := &store.Source{Name: name, Kind: kind, Enabled: true, Project: project}
		if err := s.store.SaveSource(ctx, x); err != nil {
			t.Fatal(err)
		}
		return x.ID
	}
	money := src("Pocket Money", "sqlite", "pocket-money")
	etc := src("System: /etc", "host_command", "")
	forgejo := src("Forgejo", "postgres", "forgejo")
	moneyJob := addJob(t, s, "Money only", neverNow(), true, money)
	nightly := addJob(t, s, "Nightly", neverNow(), true, money, etc)
	forgejoJob := addJob(t, s, "Forgejo", neverNow(), true, forgejo)
	clips := addJob(t, s, "Pocket Clips (NAS only)", neverNow(), true)

	now := time.Now().UTC()
	y := time.Date(now.Year(), now.Month(), now.Day(), 3, 0, 0, 0, time.UTC).AddDate(0, 0, -1)
	yday := y.Format("2006-01-02")
	addRun(t, s, nightly, "backup", "success", y, 10*time.Minute, 1000, 5000, "")
	addRun(t, s, nightly, "backup", "failed", y.Add(time.Hour), 90*time.Second, 0, 0, "restic: open /home/someone/SECRET-MARKER/db.sqlite: permission denied")
	addRun(t, s, moneyJob, "backup", "warning", y.Add(2*time.Hour), 30*time.Second, 200, 0, "SECRET-MARKER partial")
	addRun(t, s, forgejoJob, "backup", "success", y, 5*time.Second, 300, 0, "")
	addRun(t, s, clips, "backup", "success", y, 4*time.Second, 400, 0, "")
	addRun(t, s, nightly, "backup", "running", y.Add(3*time.Hour), 0, 0, 0, "")
	addRun(t, s, nightly, "check", "failed", y, time.Minute, 0, 0, "SECRET-MARKER check")
	addRun(t, s, nightly, "backup", "success", now.AddDate(0, 0, -120), time.Minute, 7, 0, "") // before the default window
	if _, err := s.store.DB.Exec(`UPDATE runs SET summary = 'SECRET-MARKER summary', log = 'SECRET-MARKER log'`); err != nil {
		t.Fatal(err)
	}
	results, _ := json.Marshal([]map[string]any{
		{"source_id": money, "name": "Pocket Money", "status": "failed", "reason": "SECRET-MARKER /data/money.db is damaged"},
		{"source_id": etc, "name": "System: /etc", "status": "passed"},
	})
	if _, err := s.store.DB.Exec(`INSERT INTO drills (trigger, status, started_at, finished_at, results, error) VALUES ('schedule', 'failed', ?, ?, ?, 'SECRET-MARKER drill')`,
		y.Add(4*time.Hour).Format(time.RFC3339Nano), y.Add(5*time.Hour).Format(time.RFC3339Nano), string(results)); err != nil {
		t.Fatal(err)
	}

	// who reaches the route, and what else the homelab scope reaches
	for _, c := range []struct {
		tok, method, path string
		want              int
	}{
		{"pcx_owner_homelab", "GET", "/pocket/homelab", 200},
		{"pcx_owner_both", "GET", "/pocket/homelab", 200},
		{adminTok, "GET", "/pocket/homelab", 200},
		// not an admin in Core (whatever this app thinks), or not an admin here
		{"pcx_member_homelab", "GET", "/pocket/homelab", 403},
		{"pcx_demoted_homelab", "GET", "/pocket/homelab", 403},
		{memberTok, "GET", "/pocket/homelab", 403},
		// other scopes do not reach it
		{"pcx_owner_move", "GET", "/pocket/homelab", 403},
		{"pcx_owner_day", "GET", "/pocket/homelab", 403},
		{"pcx_owner_widget", "GET", "/pocket/homelab", 403},
		{"pcx_owner_read", "GET", "/pocket/homelab", 403},
		{"pcx_owner_jobs", "GET", "/pocket/homelab", 403},
		{"pcx_owner_homelab", "POST", "/pocket/homelab", 405}, // only GET exists
		// the homelab scope reaches nothing else
		{"pcx_owner_homelab", "GET", "/auth/me", 403},
		{"pcx_owner_homelab", "GET", "/overview", 403},
		{"pcx_owner_homelab", "GET", "/widget", 403},
		{"pcx_owner_homelab", "GET", "/pocket/widget", 403},
		{"pcx_owner_homelab", "GET", "/pocket/day/" + yday, 403},
		{"pcx_owner_homelab", "GET", "/scheduled-jobs", 403},
		{"pcx_owner_homelab", "GET", "/runs", 403},
		{"pcx_owner_homelab", "GET", "/jobs", 403},
		{"pcx_owner_homelab", "GET", "/sources", 403},
		// a token with it and another scope keeps that other scope
		{"pcx_owner_both", "GET", "/widget", 200},
		{"pcx_owner_both", "GET", "/jobs", 403},
	} {
		if code := h.do(c.tok, c.method, c.path, nil, nil); code != c.want {
			t.Errorf("%s %s %s → %d, want %d", c.tok, c.method, c.path, code, c.want)
		}
	}
	var e map[string]any
	if code := h.do("pcx_member_homelab", "GET", "/pocket/homelab", nil, &e); code != 403 || e["error"] != "admins only" {
		t.Fatalf("member: %d %v", code, e)
	}

	// the answer
	code, body := h.raw("pcx_owner_homelab", "/pocket/homelab")
	if code != 200 {
		t.Fatalf("homelab: %d %s", code, body)
	}
	if strings.Contains(string(body), "SECRET-MARKER") || strings.Contains(string(body), "/home/") || strings.Contains(string(body), "example.com") {
		t.Fatalf("private text in the answer: %s", body)
	}
	var rep homelabReport
	if err := json.Unmarshal(body, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.SchemaVersion != "1" || rep.App != "backups" || !rep.Complete || rep.Until != now.Format("2006-01-02") ||
		rep.Since != now.AddDate(0, 0, -90).Format("2006-01-02") || rep.GeneratedAt == "" {
		t.Fatalf("header: %+v", rep)
	}
	for _, m := range []string{"backup_runs", "backup_failed", "backup_bytes", "backup_seconds"} {
		if rep.Metrics[m] == "" {
			t.Errorf("metric %s has no label: %v", m, rep.Metrics)
		}
	}
	got := map[string]float64{}
	for _, d := range rep.Days {
		if d.Value == 0 {
			t.Errorf("a zero row: %+v", d)
		}
		got[d.Day+"|"+d.Target+"|"+d.Name+"|"+d.Metric] = d.Value
	}
	want := map[string]float64{
		yday + "|box|Nightly|backup_runs":                      2,
		yday + "|box|Nightly|backup_failed":                    1,
		yday + "|box|Nightly|backup_bytes":                     1000,
		yday + "|box|Nightly|backup_seconds":                   690,
		yday + "|money|Money only|backup_runs":                 1,
		yday + "|money|Money only|backup_failed":               1,
		yday + "|money|Money only|backup_bytes":                200,
		yday + "|money|Money only|backup_seconds":              30,
		yday + "||Forgejo|backup_runs":                         1,
		yday + "||Forgejo|backup_bytes":                        300,
		yday + "||Forgejo|backup_seconds":                      5,
		yday + "|clips|Pocket Clips (NAS only)|backup_runs":    1,
		yday + "|clips|Pocket Clips (NAS only)|backup_bytes":   400,
		yday + "|clips|Pocket Clips (NAS only)|backup_seconds": 4,
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("rows: got %v", got)
	}
	if len(rep.Events) != 3 {
		t.Fatalf("events: %+v", rep.Events)
	}
	if ev := rep.Events[0]; ev.Kind != "backup_failed" || ev.Detail != "restore test failed" || ev.Target != "money" || ev.Name != "Pocket Money" || ev.URL != "https://backups.example.org/restore" {
		t.Errorf("restore test event: %+v", ev)
	}
	if ev := rep.Events[1]; ev.Detail != "partly failed" || ev.Target != "money" || ev.Name != "Money only" || ev.Value != 1 || !strings.HasPrefix(ev.URL, "https://backups.example.org/runs/") {
		t.Errorf("partly failed event: %+v", ev)
	}
	if ev := rep.Events[2]; ev.Detail != "failed" || ev.Target != "box" || ev.Name != "Nightly" || ev.At != y.Add(time.Hour).Format(time.RFC3339) {
		t.Errorf("failed event: %+v", ev)
	}

	// since
	var r2 homelabReport
	if code := h.do("pcx_owner_homelab", "GET", "/pocket/homelab?since="+now.AddDate(0, 0, -200).Format("2006-01-02"), nil, &r2); code != 200 {
		t.Fatalf("since 200 days: %d", code)
	}
	old := 0
	for _, d := range r2.Days {
		if d.Metric == "backup_runs" && d.Name == "Nightly" {
			old += int(d.Value)
		}
	}
	if old != 3 {
		t.Errorf("200 days back: %d Nightly runs, want 3", old)
	}
	if code := h.do("pcx_owner_homelab", "GET", "/pocket/homelab?since="+now.Format("2006-01-02"), nil, &r2); code != 200 || len(r2.Days) != 0 || len(r2.Events) != 0 {
		t.Errorf("since today: %d %+v", code, r2)
	}
	if code := h.do("pcx_owner_homelab", "GET", "/pocket/homelab?since=2001-01-01", nil, &r2); code != 200 || r2.Since != now.AddDate(0, 0, -400).Format("2006-01-02") {
		t.Errorf("at most 400 days: %d since %s", code, r2.Since)
	}
	for _, bad := range []string{"yesterday", "2026-13-01", "2026-11-31", "02.12.2026", "2026-12-02T00:00:00Z"} {
		if code := h.do("pcx_owner_homelab", "GET", "/pocket/homelab?since="+bad, nil, &e); code != 400 {
			t.Errorf("since=%s → %d, want 400", bad, code)
		}
	}
	// a member learns nothing, not even whether since is valid
	if code := h.do("pcx_member_homelab", "GET", "/pocket/homelab?since=bad", nil, nil); code != 403 {
		t.Errorf("member with a bad since: %d", code)
	}

	// the manifest offers the scope
	m := manifest()
	if m == nil {
		t.Fatal("never registered")
	}
	offered := false
	for _, o := range m["offers"].([]any) {
		if o.(map[string]any)["scope"] == scopeHomelab {
			offered = true
		}
	}
	if !offered {
		t.Errorf("the manifest does not offer %s: %v", scopeHomelab, m["offers"])
	}
}

func TestHomelabLinkScopes(t *testing.T) {
	req := func(m, p string) *http.Request { return httptest.NewRequest(m, p, nil) }
	for _, c := range []struct {
		scopes []string
		r      *http.Request
		want   bool
	}{
		{[]string{scopeHomelab}, req("GET", homelabPath), true},
		{[]string{scopeHomelab}, req("POST", homelabPath), false},
		{[]string{scopeHomelab}, req("GET", "/api/v1/auth/me"), false},
		{[]string{scopeHomelab}, req("GET", "/api/v1/widget"), false},
		{[]string{scopeHomelab}, req("GET", "/api/v1/pocket/widget"), false},
		{[]string{"backups:read"}, req("GET", homelabPath), false},
		{[]string{"jobs:read", "jobs:run"}, req("GET", homelabPath), false},
		{[]string{"move:export"}, req("GET", homelabPath), false},
		{[]string{core.ScopeDay, core.ScopeSearch, core.ScopeWidget}, req("GET", homelabPath), false},
		{[]string{scopeHomelab, "backups:read"}, req("GET", "/api/v1/widget"), true},
		{[]string{scopeHomelab, "backups:read"}, req("GET", "/api/v1/auth/me"), true},
	} {
		if got := linkAllows(c.scopes, c.r); got != c.want {
			t.Errorf("%v %s %s → %v, want %v", c.scopes, c.r.Method, c.r.URL.Path, got, c.want)
		}
	}
}

func TestNameTarget(t *testing.T) {
	for in, want := range map[string]string{
		"Pocket Money": "money", "pocket money": "money", "Pocket Clips (NAS only)": "clips", "Pocket Photo Lab": "photolab",
		"Nightly": "", "Money": "", "Pocket": "", "Pocket ünicode": "", "System: /etc": "",
	} {
		if got := nameTarget(in); got != want {
			t.Errorf("nameTarget(%q) = %q, want %q", in, got, want)
		}
	}
	for _, c := range []struct{ kind, project, name, want string }{
		{"sqlite", "pocket-money", "Money DB", "money"},
		{"sqlite", "pocket-core", "Pocket Core", "core"},
		{"host_command", "", "System: /etc", "box"},
		{"postgres", "forgejo", "Forgejo", ""},
		{"sqlite", "", "Pocket Money", "money"},
	} {
		if got := sourceTarget(c.kind, c.project, c.name); got != c.want {
			t.Errorf("sourceTarget(%v) = %q, want %q", c, got, c.want)
		}
	}
}

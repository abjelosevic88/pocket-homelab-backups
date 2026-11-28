package server

import (
	"context"
	"testing"
	"time"

	"github.com/abjelosevic88/pocket-homelab-backups/internal/engine"
	"github.com/abjelosevic88/pocket-homelab-backups/internal/store"
)

func TestNextDrillApp(t *testing.T) {
	ids := []int64{3, 5, 9}
	cases := map[int64]int64{0: 3, 3: 5, 5: 9, 9: 3, 4: 5, 100: 3}
	for last, want := range cases {
		if got := nextDrillApp(ids, last); got != want {
			t.Errorf("after %d: %d, want %d", last, got, want)
		}
	}
	if got := nextDrillApp(nil, 7); got != 0 {
		t.Errorf("nothing to test: %d, want 0", got)
	}
}

// The turn is remembered in the database: week after week each app comes
// up once, Pocket Core is never one of them, and an app added later joins.
func TestDrillRotation(t *testing.T) {
	_, s := newHarness(t)
	ctx := context.Background()
	repo := &store.Repository{Name: "Nightly", Location: "local", Path: "/backups/repo", PasswordFile: "/x"}
	usb := &store.Repository{Name: "USB", Location: "usb", Path: "/mnt/usb/repo", PasswordFile: "/x"}
	for _, r := range []*store.Repository{repo, usb} {
		if err := s.store.SaveRepository(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	src := func(name, project, kind string) int64 {
		x := &store.Source{Name: name, Kind: kind, Enabled: true, Project: project, Config: store.SourceConfig{Path: "/home/u/" + project + "/data/" + project + ".db"}}
		if err := s.store.SaveSource(ctx, x); err != nil {
			t.Fatal(err)
		}
		return x.ID
	}
	core := src("Pocket Core", "pocket-core", "sqlite")
	notes := src("Pocket Notes", "pocket-notes", "sqlite")
	tasks := src("Pocket Tasks", "pocket-tasks", "sqlite")
	other := src("Jellyfin", "jellyfin", "sqlite")       // not a Pocket app
	dump := src("Pocket Thing", "pocket-thing", "paths") // not a database
	onUSB := src("Pocket Music", "pocket-music", "sqlite")
	job := &store.Job{Name: "Nightly", Kind: "backup", Engine: "pocket", RepositoryID: &repo.ID, Enabled: true, SourceIDs: []int64{core, notes, tasks, other, dump}}
	usbJob := &store.Job{Name: "USB", Kind: "backup", Engine: "pocket", RepositoryID: &usb.ID, Enabled: true, SourceIDs: []int64{onUSB}}
	for _, j := range []*store.Job{job, usbJob} {
		if err := s.store.SaveJob(ctx, j); err != nil {
			t.Fatal(err)
		}
	}

	c, apps := s.drillTargets(ctx)
	if c == nil || c.Source.ID != core || c.Role != "core" || c.Job.ID != job.ID {
		t.Fatalf("Pocket Core not found: %+v", c)
	}
	if len(apps) != 2 || apps[0].Source.ID != notes || apps[1].Source.ID != tasks {
		t.Fatalf("apps = %+v, want Notes and Tasks", apps)
	}
	turns := []int64{}
	for week := 0; week < 4; week++ {
		_, apps := s.drillTargets(ctx)
		turns = append(turns, s.takeTurn(ctx, apps).Source.ID)
	}
	want := []int64{notes, tasks, notes, tasks}
	for i := range want {
		if turns[i] != want[i] {
			t.Fatalf("turns = %v, want %v", turns, want)
		}
	}
	// a new app joins the round after the one tested last
	added := src("Pocket Zoo", "pocket-zoo", "sqlite")
	job.SourceIDs = append(job.SourceIDs, added)
	if err := s.store.SaveJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	_, apps = s.drillTargets(ctx)
	if got := s.takeTurn(ctx, apps).Source.ID; got != added {
		t.Fatalf("after Tasks came %d, want the new app %d", got, added)
	}
	if got := s.whoseTurn(ctx, apps).Source.ID; got != notes {
		t.Fatalf("then %d, want Notes again", got)
	}
}

func TestPickSnapshot(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 11, d, 4, 15, 0, 0, time.UTC) }
	file := "/home/u/backups/staging/db/pocket-notes-db.sqlite3"
	snaps := []engine.Snapshot{
		{ID: "a", Time: day(20), Paths: []string{"/home/u/backups/staging"}},                              // old, no tag
		{ID: "b", Time: day(26), Paths: []string{"/home/u/backups/staging"}, Tags: []string{"job:3"}},     // tagged
		{ID: "c", Time: day(27), Paths: []string{"/home/u/backups/staging"}, Tags: []string{"job:3"}},     // tagged, newest
		{ID: "d", Time: day(28), Paths: []string{"/mnt/storage/forgejo"}, Tags: []string{"job:3"}},        // does not hold it
		{ID: "e", Time: day(28), Paths: []string{"/home/u/backups/staging"}, Tags: []string{"job:6"}},     // another job
		{ID: "f", Time: day(28), Paths: []string{"/home/u/backups/staging-old"}, Tags: []string{"job:3"}}, // only a similar name
	}
	if sn := pickSnapshot(snaps, 3, file); sn == nil || sn.ID != "c" {
		t.Fatalf("got %+v, want c", sn)
	}
	if sn := pickSnapshot(snaps, 9, file); sn == nil || sn.ID != "e" {
		t.Fatalf("no tagged snapshot: got %+v, want the newest that holds the file (e)", sn)
	}
	if sn := pickSnapshot(snaps[3:4], 3, file); sn != nil {
		t.Fatalf("nothing holds the file: got %+v", sn)
	}
}

// Settings: on by default on Sunday morning, and a schedule must parse.
func TestDrillSettingsAPI(t *testing.T) {
	h, s := newHarness(t)
	tok := h.user(s, "admin@example.com", "admin")
	var got struct {
		Settings drillSettings `json:"settings"`
		Running  bool          `json:"running"`
	}
	if code := h.do(tok, "GET", "/restore-test", nil, &got); code != 200 || !got.Settings.Enabled || got.Settings.Schedule != DefaultDrillSchedule {
		t.Fatalf("defaults: %d %+v", code, got)
	}
	if code := h.do(tok, "PUT", "/restore-test", map[string]any{"schedule": "not a schedule"}, nil); code != 400 {
		t.Fatalf("a bad schedule: %d, want 400", code)
	}
	if code := h.do(tok, "PUT", "/restore-test", map[string]any{"enabled": false, "schedule": "30 6 * * 6"}, &got); code != 200 || got.Settings.Enabled || got.Settings.Schedule != "30 6 * * 6" {
		t.Fatalf("save: %d %+v", code, got)
	}
	member := h.user(s, "member@example.com", "member")
	if code := h.do(member, "POST", "/restore-test/run", nil, nil); code != 403 {
		t.Fatalf("a member started a test: %d", code)
	}
}

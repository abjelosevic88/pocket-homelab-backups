package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/abjelosevic88/pocket-homelab-backups/internal/engine"
	"github.com/abjelosevic88/pocket-homelab-backups/internal/store"
)

// The restore test ("drill"): once a week Pocket Core's database and one
// other Pocket app's database (taken in turn, week by week) come out of the
// newest backup into a throwaway folder. Each must open, have tables and
// pass SQLite's own integrity check; then the app's own image is started on
// the copy, cut off from everything, and must answer its health check. The
// folder and the container are always removed afterwards. A failure is
// sent like a failed backup; a pass is quiet.

const (
	drillKeyEnabled  = "drill_enabled"
	drillKeySchedule = "drill_schedule"
	drillKeyLastApp  = "drill_last_app" // the source tested last, for the turn
	// DefaultDrillSchedule is Sunday 07:00, after the Sunday checks and prunes.
	DefaultDrillSchedule = "0 7 * * 0"
	drillTimeLimit       = 45 * time.Minute
	drillTitle           = "Restore test"
	drillDirPrefix       = "restore-test-"
	staleBackupDays      = 8
)

var errDrillBusy = errors.New("a restore test is already running")

type drillState struct {
	mu   sync.Mutex
	busy bool
}

// drillSettings are the switch and the schedule (box-wide).
type drillSettings struct {
	Enabled  bool   `json:"enabled"`
	Schedule string `json:"schedule"`
}

func (s *Server) drillSettings(ctx context.Context) drillSettings {
	st := drillSettings{Enabled: s.store.BoxSetting(ctx, drillKeyEnabled) != "0", Schedule: s.store.BoxSetting(ctx, drillKeySchedule)}
	if st.Schedule == "" {
		st.Schedule = DefaultDrillSchedule
	}
	return st
}

// drillTarget is one database to test and the backup it comes from.
type drillTarget struct {
	Source store.Source
	Role   string // core | app
	Job    *store.Job
	Repo   *store.Repository
}

// isPocketApp says whether a source is a Pocket app's own SQLite database.
func isPocketApp(src *store.Source) bool {
	return src.Kind == "sqlite" && src.Enabled && strings.HasPrefix(src.Project, "pocket-")
}

// drillTargets finds Pocket Core's database and the other Pocket apps'
// databases that a backup job of this app holds (USB disks are left out:
// they are offline most of the time).
func (s *Server) drillTargets(ctx context.Context) (core *drillTarget, apps []drillTarget) {
	sources, _ := s.store.ListSources(ctx)
	jobs, _ := s.store.ListJobs(ctx)
	repos, _ := s.store.ListRepositories(ctx)
	repoByID := map[int64]*store.Repository{}
	for i := range repos {
		repoByID[repos[i].ID] = &repos[i]
	}
	for i := range sources {
		src := sources[i]
		if !isPocketApp(&src) {
			continue
		}
		job, repo := pickDrillJob(src.ID, jobs, repoByID)
		if job == nil {
			continue
		}
		t := drillTarget{Source: src, Role: "app", Job: job, Repo: repo}
		if src.Project == "pocket-core" {
			if core == nil {
				t.Role = "core"
				core = &t
			}
			continue
		}
		apps = append(apps, t)
	}
	sort.Slice(apps, func(i, k int) bool { return apps[i].Source.ID < apps[k].Source.ID })
	return core, apps
}

// pickDrillJob chooses the backup a source is tested from: a job of this
// app that holds it, switched on first, a repository on this box first.
func pickDrillJob(sourceID int64, jobs []store.Job, repos map[int64]*store.Repository) (*store.Job, *store.Repository) {
	var best *store.Job
	var bestRepo *store.Repository
	score := func(j *store.Job, r *store.Repository) int {
		n := 0
		if j.Enabled {
			n += 2
		}
		if r.Location == "local" {
			n++
		}
		return n
	}
	for i := range jobs {
		j := &jobs[i]
		if j.Kind != "backup" || j.Engine != "pocket" || j.RepositoryID == nil {
			continue
		}
		r := repos[*j.RepositoryID]
		if r == nil || r.Location == "usb" {
			continue
		}
		holds := false
		for _, id := range j.SourceIDs {
			if id == sourceID {
				holds = true
			}
		}
		if holds && (best == nil || score(j, r) > score(best, bestRepo)) {
			best, bestRepo = j, r
		}
	}
	return best, bestRepo
}

// nextDrillApp is the app whose turn it is: the first source id after the
// one tested last, starting again from the beginning after the end. ids
// are sorted. 0 when there is nothing to test.
func nextDrillApp(ids []int64, last int64) int64 {
	if len(ids) == 0 {
		return 0
	}
	for _, id := range ids {
		if id > last {
			return id
		}
	}
	return ids[0]
}

// whoseTurn is the app to test next (nil when there is none).
func (s *Server) whoseTurn(ctx context.Context, apps []drillTarget) *drillTarget {
	ids := make([]int64, 0, len(apps))
	for _, a := range apps {
		ids = append(ids, a.Source.ID)
	}
	last, _ := strconv.ParseInt(s.store.BoxSetting(ctx, drillKeyLastApp), 10, 64)
	next := nextDrillApp(ids, last)
	for i := range apps {
		if apps[i].Source.ID == next {
			return &apps[i]
		}
	}
	return nil
}

// takeTurn picks the app to test now and remembers it, so the next test
// takes the one after it.
func (s *Server) takeTurn(ctx context.Context, apps []drillTarget) *drillTarget {
	t := s.whoseTurn(ctx, apps)
	if t != nil {
		_ = s.store.SetBoxSetting(context.WithoutCancel(ctx), drillKeyLastApp, strconv.FormatInt(t.Source.ID, 10))
	}
	return t
}

// pickSnapshot finds the newest snapshot of a job that holds file: tagged
// for the job first, else any snapshot that covers the file (older ones,
// made before the job had its tag).
func pickSnapshot(snaps []engine.Snapshot, jobID int64, file string) *engine.Snapshot {
	tag := fmt.Sprintf("job:%d", jobID)
	covers := func(sn *engine.Snapshot) bool {
		for _, p := range sn.Paths {
			if underAny(file, []string{filepath.Clean(p)}) {
				return true
			}
		}
		return false
	}
	var tagged, newest *engine.Snapshot
	for i := range snaps {
		sn := &snaps[i]
		if !covers(sn) {
			continue
		}
		hasTag := false
		for _, t := range sn.Tags {
			if t == tag {
				hasTag = true
			}
		}
		if hasTag && (tagged == nil || sn.Time.After(tagged.Time)) {
			tagged = sn
		}
		if newest == nil || sn.Time.After(newest.Time) {
			newest = sn
		}
	}
	if tagged != nil {
		return tagged
	}
	return newest
}

// StartDrill starts a restore test in the background.
func (s *Server) StartDrill(ctx context.Context, trigger string, userID int64) (*store.Run, error) {
	s.drill.mu.Lock()
	if s.drill.busy {
		s.drill.mu.Unlock()
		return nil, errDrillBusy
	}
	s.drill.busy = true
	s.drill.mu.Unlock()
	done := func() {
		s.drill.mu.Lock()
		s.drill.busy = false
		s.drill.mu.Unlock()
	}
	r := &store.Run{Kind: "drill", Trigger: trigger, Title: drillTitle}
	if userID > 0 {
		r.UserID = &userID
	}
	rn, err := s.begin(ctx, r)
	if err != nil {
		done()
		return nil, err
	}
	d := &store.Drill{RunID: &r.ID, Trigger: trigger}
	if err := s.store.CreateDrill(ctx, d); err != nil {
		rn.finish("failed", "", err)
		done()
		return nil, err
	}
	go func() {
		defer done()
		s.runDrill(rn, d)
	}()
	return r, nil
}

func (s *Server) runDrill(rn *runner, d *store.Drill) {
	ctx, cancel := context.WithTimeout(rn.ctx, drillTimeLimit)
	defer cancel()
	base := s.cfg.TmpDir
	if base == "" {
		base = os.TempDir()
	}
	// what an earlier test left behind when the app stopped in the middle
	s.eng.RemoveDrillContainers(ctx)
	if old, _ := filepath.Glob(filepath.Join(base, drillDirPrefix+"*")); len(old) > 0 {
		for _, p := range old {
			_ = engine.RemoveAll(p)
		}
	}
	root, err := os.MkdirTemp(base, drillDirPrefix)
	if err != nil {
		s.endDrill(rn, d, fmt.Errorf("no room for the test: %w", err))
		return
	}
	defer func() {
		if err := engine.RemoveAll(root); err != nil {
			s.log.Warn("restore test: the throwaway folder could not be removed", "dir", root, "err", err)
		}
	}()

	core, apps := s.drillTargets(ctx)
	targets := []drillTarget{}
	if core != nil {
		targets = append(targets, *core)
	} else if s.core.Configured() {
		d.Results = append(d.Results, store.DrillResult{Name: "Pocket Core", Role: "core", Status: "failed",
			Reason: "Pocket Core's database is not in any backup job", Checks: []store.DrillCheck{}})
		rn.step("Pocket Core", func() (string, string, error) { return "", "", errors.New("its database is not in any backup job") }) //nolint:errcheck
	}
	if t := s.takeTurn(ctx, apps); t != nil {
		targets = append(targets, *t)
	}
	if len(targets) == 0 && len(d.Results) == 0 {
		s.endDrill(rn, d, errors.New("no Pocket app database is in a backup job yet"))
		return
	}
	for i, t := range targets {
		if ctx.Err() != nil {
			break
		}
		dir := filepath.Join(root, strconv.Itoa(i+1))
		var res store.DrillResult
		rn.step(t.Source.Name, func() (string, string, error) { //nolint:errcheck
			res = s.drillOne(ctx, rn, dir, t)
			switch res.Status {
			case "failed":
				return "", "", errors.New(res.Reason)
			case "warning":
				return res.Reason, "warning", nil
			}
			return res.Reason, "ok", nil
		})
		d.Results = append(d.Results, res)
		_ = s.store.UpdateDrill(context.WithoutCancel(ctx), d)
		_ = engine.RemoveAll(dir) // each copy goes as soon as it is checked
	}
	var stopErr error
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		stopErr = fmt.Errorf("the test took longer than %d minutes and was stopped", int(drillTimeLimit.Minutes()))
	}
	s.endDrill(rn, d, stopErr)
}

// endDrill records how the test went and tells the admins when it failed.
func (s *Server) endDrill(rn *runner, d *store.Drill, err error) {
	ctx := context.WithoutCancel(rn.ctx)
	status := "passed"
	failed := []string{}
	for _, r := range d.Results {
		switch r.Status {
		case "failed":
			status = "failed"
			failed = append(failed, r.Name+": "+r.Reason)
		case "warning":
			if status == "passed" {
				status = "warning"
			}
		}
	}
	if err != nil {
		status = "failed"
		d.Error = err.Error()
		failed = append(failed, err.Error())
	}
	runStatus := map[string]string{"passed": "success", "warning": "warning", "failed": "failed"}[status]
	if rn.ctx.Err() != nil && !errors.Is(rn.ctx.Err(), context.DeadlineExceeded) {
		status, runStatus = "cancelled", "cancelled"
	}
	d.Status = status
	d.FinishedAt = store.Now()
	_ = s.store.UpdateDrill(ctx, d)
	names := []string{}
	for _, r := range d.Results {
		names = append(names, r.Name)
	}
	summary := ""
	switch status {
	case "passed":
		summary = joinAnd(names) + ": restored and checked, all good"
	case "warning":
		summary = joinAnd(names) + ": restored, with something to look at"
	}
	rn.finish(runStatus, summary, err)
	if status == "failed" {
		s.notifyAdmins(ctx, "failure", "Restore test FAILED",
			"A database could not be brought back from the newest backup. "+strings.Join(failed, " · ")+".", "failure")
	}
}

// drillOne restores one database into dir and checks it.
func (s *Server) drillOne(ctx context.Context, rn *runner, dir string, t drillTarget) store.DrillResult {
	src := t.Source
	res := store.DrillResult{SourceID: src.ID, Name: src.Name, Role: t.Role, JobID: t.Job.ID, JobName: t.Job.Name,
		RepositoryID: t.Repo.ID, Repository: t.Repo.Name, Status: "passed", Checks: []store.DrillCheck{}}
	check := func(name, status, detail string) {
		res.Checks = append(res.Checks, store.DrillCheck{Name: name, Status: status, Detail: detail})
	}
	fail := func(name, reason string) store.DrillResult {
		check(name, "failed", reason)
		res.Status, res.Reason = "failed", reason
		rn.log.Printf("  %s: %s", name, reason)
		return res
	}
	file := filepath.Join(s.stagingDir(t.Job), engine.DefaultOutput(&src))
	spec, err := s.repoSpec(ctx, t.Repo)
	if err != nil {
		return fail("Restore", err.Error())
	}
	spec.Background = true

	// read the backup while nothing else of this app works on it (a prune
	// could take away what is being read)
	lock := s.repoLock(t.Repo.ID)
	if !lockWithin(ctx, lock) {
		return fail("Restore", t.Repo.Name+" stayed busy with other work")
	}
	rn.log.Printf("  reading the backups in %s", t.Repo.Name)
	snaps, err := s.eng.Snapshots(ctx, spec)
	var snap *engine.Snapshot
	if err == nil {
		snap = pickSnapshot(snaps, t.Job.ID, file)
	}
	dest := filepath.Join(dir, "restored", filepath.Base(file))
	var size int64
	if err == nil && snap != nil {
		res.Snapshot, res.SnapshotTime = snap.ShortID, snap.Time.UTC().Format(time.RFC3339)
		rn.log.Printf("  restoring %s from backup %s (%s)", file, snap.ShortID, snap.Time.Local().Format("2 Jan 15:04"))
		size, err = s.eng.RestoreFile(ctx, spec, snap.ID, file, dest)
	}
	lock.Unlock()
	switch {
	case err != nil && snap == nil:
		return fail("Restore", t.Repo.Name+" could not be read: "+errText(err))
	case snap == nil:
		return fail("Restore", "No backup of it was found in "+t.Repo.Name)
	case err != nil:
		return fail("Restore", "It could not be taken out of the backup: "+errText(err))
	case size == 0:
		return fail("Restore", "The copy in the backup is empty")
	}
	res.Size = size
	check("Restore", "ok", fmt.Sprintf("%s from the backup of %s", engine.HumanBytes(size), snap.Time.Local().Format("2 Jan 15:04")))

	rn.log.Printf("  checking the database (integrity check)")
	rep := s.eng.CheckSQLiteFile(ctx, dest)
	res.Tables = rep.Tables
	status, reason := rep.Verdict()
	if rep.Error != "" {
		return fail("Opens", reason)
	}
	check("Opens", "ok", fmt.Sprintf("%d tables", rep.Tables))
	if status == "failed" {
		return fail("No damage", reason)
	}
	check("No damage", "ok", "integrity check: ok")
	if rep.ForeignKeyProblems > 0 {
		check("Links between tables", "warning", fmt.Sprintf("%d row(s) point to rows that are missing", rep.ForeignKeyProblems))
		res.Status, res.Reason = "warning", reason
	} else {
		check("Links between tables", "ok", "")
	}

	detail, st, err := s.drillAppStart(ctx, rn, dir, src, dest)
	if err != nil {
		return fail("App starts", "The app does not start on it: "+err.Error())
	}
	check("App starts", st, detail)
	if age := time.Since(snap.Time); age > staleBackupDays*24*time.Hour && res.Status == "passed" {
		res.Status, res.Reason = "warning", fmt.Sprintf("The newest backup of it is %d days old", int(age.Hours()/24))
		return res
	}
	if res.Status == "passed" {
		res.Reason = fmt.Sprintf("Restored (%s) and checked: opens, %d tables, no damage", engine.HumanBytes(size), rep.Tables)
		if st == "ok" {
			res.Reason += ", the app starts on it"
		}
	}
	return res
}

// drillAppStart starts the app's own image on the restored copy, when the
// app runs on this box and has a health check. It answers "skipped" (no
// error) when that cannot be done.
func (s *Server) drillAppStart(ctx context.Context, rn *runner, dir string, src store.Source, restored string) (string, string, error) {
	if src.Project == "pocket-backups" {
		return "not tried for Pocket Backups itself", "skipped", nil
	}
	if s.cfg.DockerHost == "" {
		if _, err := os.Stat("/var/run/docker.sock"); err != nil {
			return "Docker is not reachable from here", "skipped", nil
		}
	}
	cs, err := s.eng.Containers(ctx)
	if err != nil {
		return "Docker did not answer: " + errText(err), "skipped", nil
	}
	var app *engine.Container
	var mount engine.Mount
	for i := range cs {
		c := &cs[i]
		if c.Project != src.Project {
			continue
		}
		for _, m := range c.Mounts {
			if m.Type == "bind" && filepath.Clean(m.Source) != "/" && underAny(src.Config.Path, []string{filepath.Clean(m.Source)}) && len(m.Source) > len(mount.Source) {
				app, mount = c, m
			}
		}
	}
	if app == nil {
		return "the app is not running on this box", "skipped", nil
	}
	rel, err := filepath.Rel(filepath.Clean(mount.Source), src.Config.Path)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "its data folder was not found", "skipped", nil
	}
	data := filepath.Join(dir, "app")
	target := filepath.Join(data, rel)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return "", "", err
	}
	if err := os.Rename(restored, target); err != nil {
		return "", "", err
	}
	rn.log.Printf("  starting %s's own image on the copy (no network, removed after)", app.Name)
	detail, err := s.eng.TryAppStart(ctx, engine.AppStart{Container: app.Name, DataDir: data, MountDest: mount.Destination,
		EnvFile: filepath.Join(dir, "env"), Name: fmt.Sprintf("pocket-backups-restore-test-%d", src.ID), Wait: 2 * time.Minute}, rn.log)
	if errors.Is(err, engine.ErrNoHealthCheck) {
		return "the app has no health check to ask", "skipped", nil
	}
	if err != nil {
		return "", "", err
	}
	return detail, "ok", nil
}

// lockWithin takes a lock, giving up when ctx ends.
func lockWithin(ctx context.Context, m *sync.Mutex) bool {
	for {
		if m.TryLock() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(5 * time.Second):
		}
	}
}

// dueDrill starts the weekly test when its time comes.
func (s *Server) dueDrill(ctx context.Context, prev, now time.Time) {
	st := s.drillSettings(ctx)
	if !st.Enabled || !due(st.Schedule, prev, now) || s.firedRecently("drill", now) {
		return
	}
	if _, err := s.StartDrill(ctx, "schedule", 0); err != nil {
		s.log.Warn("scheduled restore test did not start", "err", err)
	} else {
		s.log.Info("scheduled restore test started")
	}
}

// ---------- API ----------

func (s *Server) handleGetDrill(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	ctx := r.Context()
	st := s.drillSettings(ctx)
	recent, err := s.store.ListDrills(ctx, 8)
	if err != nil {
		s.fail(w, err, "restore tests")
		return
	}
	out := map[string]any{"settings": st, "recent": recent}
	if c, err := engine.ParseCron(st.Schedule); err == nil && st.Enabled {
		if n := c.Next(time.Now()); !n.IsZero() {
			out["next_run"] = n.UTC().Format(time.RFC3339)
		}
	}
	core, apps := s.drillTargets(ctx)
	if t := s.whoseTurn(ctx, apps); t != nil {
		out["next_app"] = t.Source.Name
	}
	out["has_core"] = core != nil
	out["apps"] = len(apps)
	s.drill.mu.Lock()
	out["running"] = s.drill.busy
	s.drill.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handlePutDrill(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	ctx := r.Context()
	var in struct {
		Enabled  *bool   `json:"enabled"`
		Schedule *string `json:"schedule"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if in.Schedule != nil {
		sc := strings.TrimSpace(*in.Schedule)
		if sc == "" {
			sc = DefaultDrillSchedule
		}
		if _, err := engine.ParseCron(sc); err != nil {
			writeErr(w, http.StatusBadRequest, "that schedule is not valid: "+err.Error())
			return
		}
		_ = s.store.SetBoxSetting(ctx, drillKeySchedule, sc)
	}
	if in.Enabled != nil {
		v := "0"
		if *in.Enabled {
			v = "1"
		}
		_ = s.store.SetBoxSetting(ctx, drillKeyEnabled, v)
	}
	s.touch()
	writeJSON(w, http.StatusOK, map[string]any{"settings": s.drillSettings(ctx)})
}

func (s *Server) handleRunDrill(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	run, err := s.StartDrill(r.Context(), "manual", me(r))
	if errors.Is(err, errDrillBusy) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		s.fail(w, err, "restore test")
		return
	}
	writeJSON(w, http.StatusAccepted, run)
}

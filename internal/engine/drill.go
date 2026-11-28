package engine

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The restore test ("drill"): a database is taken out of a backup into a
// throwaway folder and looked at, read only as far as the repository goes.

// SQLiteReport is what a restored SQLite file looked like.
type SQLiteReport struct {
	Tables int `json:"tables"`
	// Integrity is "ok", or the problems PRAGMA integrity_check found (the first 20).
	Integrity []string `json:"integrity"`
	// ForeignKeyProblems counts rows that point at rows that are not there
	// (PRAGMA foreign_key_check, counted up to 10 000).
	ForeignKeyProblems int      `json:"foreign_key_problems"`
	ForeignKeyTables   []string `json:"foreign_key_tables,omitempty"`
	// Error is set when the file does not open or cannot be read at all.
	Error string `json:"error,omitempty"`
}

// Verdict sums a report up for people: passed | warning | failed and why.
func (r SQLiteReport) Verdict() (status, reason string) {
	switch {
	case r.Error != "":
		return "failed", "It does not open as a database: " + r.Error
	case len(r.Integrity) != 1 || r.Integrity[0] != "ok":
		first := "unknown problem"
		for _, p := range r.Integrity {
			if p = strings.TrimSpace(strings.TrimPrefix(p, "*** in database main ***")); p != "" {
				first = p
				break
			}
		}
		return "failed", "It is damaged: " + first
	case r.Tables == 0:
		return "failed", "It is empty: no tables in it"
	case r.ForeignKeyProblems > 0:
		return "warning", fmt.Sprintf("Opens and is not damaged, but %d row(s) point to rows that are missing (%s)", r.ForeignKeyProblems, strings.Join(r.ForeignKeyTables, ", "))
	}
	return "passed", fmt.Sprintf("Opens, %d tables, no damage", r.Tables)
}

var sqliteMagic = []byte("SQLite format 3\x00")

// CheckSQLite opens a database file and checks it: it has the SQLite
// header, opens, has tables, PRAGMA integrity_check says ok, and
// PRAGMA foreign_key_check finds nothing. Only ever point it at a copy.
func CheckSQLite(ctx context.Context, path string) SQLiteReport {
	rep := SQLiteReport{Integrity: []string{}}
	f, err := os.Open(path)
	if err != nil {
		rep.Error = err.Error()
		return rep
	}
	head := make([]byte, len(sqliteMagic))
	n, _ := io.ReadFull(f, head)
	f.Close()
	if n == 0 {
		rep.Error = "the file is empty"
		return rep
	}
	if !bytes.Equal(head[:n], sqliteMagic) {
		rep.Error = "the file is not a SQLite database"
		return rep
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		rep.Error = err.Error()
		return rep
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`).Scan(&rep.Tables); err != nil {
		rep.Error = err.Error()
		return rep
	}
	rows, err := db.QueryContext(ctx, `PRAGMA integrity_check(20)`)
	if err != nil {
		rep.Integrity = []string{err.Error()}
		return rep
	}
	for rows.Next() {
		var s string
		if rows.Scan(&s) == nil {
			rep.Integrity = append(rep.Integrity, s)
		}
	}
	if err := rows.Err(); err != nil {
		rep.Integrity = append(rep.Integrity, err.Error())
	}
	rows.Close()
	if len(rep.Integrity) == 0 {
		rep.Integrity = []string{"integrity check gave no answer"}
	}
	if len(rep.Integrity) != 1 || rep.Integrity[0] != "ok" {
		return rep
	}
	fk, err := db.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return rep // an old SQLite or a schema it cannot read: the integrity check is what counts
	}
	defer fk.Close()
	seen := map[string]bool{}
	for fk.Next() && rep.ForeignKeyProblems < 10000 {
		var table string
		var rowid, parent, idx any
		if fk.Scan(&table, &rowid, &parent, &idx) != nil {
			continue
		}
		rep.ForeignKeyProblems++
		if !seen[table] && len(rep.ForeignKeyTables) < 5 {
			seen[table] = true
			rep.ForeignKeyTables = append(rep.ForeignKeyTables, table)
		}
	}
	return rep
}

// CheckSQLiteFile checks a database at the lowest CPU and disk priority:
// in a separate process (this binary's check-sqlite command) when the app
// runs as its own binary, else here.
func (e *Engine) CheckSQLiteFile(ctx context.Context, path string) SQLiteReport {
	if e.SelfBin == "" {
		return CheckSQLite(ctx, path)
	}
	b, err := e.run(ctx, cmdSpec{name: e.SelfBin, args: []string{"check-sqlite", path}, background: true})
	var rep SQLiteReport
	if jerr := json.Unmarshal(b, &rep); jerr == nil && (rep.Error != "" || len(rep.Integrity) > 0) {
		return rep
	}
	if err == nil {
		err = errors.New("the check gave no answer")
	}
	if ctx.Err() != nil {
		err = errors.New("the check took too long")
	}
	return SQLiteReport{Integrity: []string{}, Error: err.Error()}
}

// RestoreFile writes one file of a snapshot to dest, at low priority. It
// only reads the repository (no lock is taken, nothing is changed).
func (e *Engine) RestoreFile(ctx context.Context, r Repo, snapshot, path, dest string) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	_, err = e.run(ctx, cmdSpec{name: e.ResticBin, args: []string{"dump", "--no-lock", snapshot, path}, env: e.resticEnv(r), stdout: f, background: true})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return 0, err
	}
	fi, err := os.Stat(dest)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// DrillLabel marks the throwaway containers of a restore test.
const DrillLabel = "pocket-backups.restore-test"

// AppStart describes starting an app's own image on a restored copy of its data.
type AppStart struct {
	Container string        // the running app container to copy (image, settings, health check)
	DataDir   string        // the folder with the restored data, mounted instead of the app's own
	MountDest string        // where that folder goes inside the container
	EnvFile   string        // where the container's settings are written for docker (removed after)
	Name      string        // the throwaway container's name
	Wait      time.Duration // how long it may take to answer
}

// ErrNoHealthCheck means the app's container has no health check to ask.
var ErrNoHealthCheck = errors.New("the app has no health check to ask")

type inspected struct {
	Image  string `json:"Image"`
	Config struct {
		Env         []string `json:"Env"`
		Cmd         []string `json:"Cmd"`
		Entrypoint  []string `json:"Entrypoint"`
		Healthcheck *struct {
			Test []string `json:"Test"`
		} `json:"Healthcheck"`
	} `json:"Config"`
	Mounts []struct {
		Type        string `json:"Type"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
	} `json:"Mounts"`
}

// TryAppStart starts a throwaway copy of an app container on restored data
// and waits until its own health check answers. The copy has no network
// (nothing gets in or out), no ports, no Docker socket; the app's other
// folders are mounted read only; it runs as this app's user with little
// CPU and memory, and it is removed afterwards whatever happened.
func (e *Engine) TryAppStart(ctx context.Context, a AppStart, log *Log) (string, error) {
	b, err := e.run(ctx, cmdSpec{name: e.DockerBin, args: e.dockerArgs("inspect", a.Container)})
	if err != nil {
		return "", err
	}
	var list []inspected
	if err := json.Unmarshal(b, &list); err != nil || len(list) == 0 {
		return "", fmt.Errorf("docker inspect %s: no answer", a.Container)
	}
	c := list[0]
	if c.Config.Healthcheck == nil || len(c.Config.Healthcheck.Test) < 2 || c.Config.Healthcheck.Test[0] == "NONE" {
		return "", ErrNoHealthCheck
	}
	var probe []string
	switch t := c.Config.Healthcheck.Test; t[0] {
	case "CMD":
		probe = t[1:]
	case "CMD-SHELL":
		probe = []string{"/bin/sh", "-c", t[1]}
	default:
		return "", ErrNoHealthCheck
	}
	var env strings.Builder
	for _, kv := range c.Config.Env {
		if !strings.ContainsAny(kv, "\r\n") {
			env.WriteString(kv + "\n")
		}
	}
	if err := os.WriteFile(a.EnvFile, []byte(env.String()), 0o600); err != nil {
		return "", err
	}
	defer os.Remove(a.EnvFile)

	args := []string{"run", "-d", "--name", a.Name, "--label", DrillLabel + "=1", "--network", "none", "--restart", "no",
		"--user", strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid()),
		"--cpus", "1", "--cpu-shares", "128", "--memory", "2g", "--pids-limit", "1024",
		"--env-file", a.EnvFile, "-v", a.DataDir + ":" + a.MountDest}
	for _, m := range c.Mounts {
		if m.Type != "bind" || m.Destination == a.MountDest || !safeExtraMount(m.Source, m.Destination) {
			continue
		}
		args = append(args, "-v", m.Source+":"+m.Destination+":ro")
	}
	if len(c.Config.Entrypoint) > 0 {
		args = append(args, "--entrypoint", c.Config.Entrypoint[0], c.Image)
		args = append(args, c.Config.Entrypoint[1:]...)
	} else {
		args = append(args, c.Image)
	}
	args = append(args, c.Config.Cmd...)

	defer func() {
		rc, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, _ = e.run(rc, cmdSpec{name: e.DockerBin, args: e.dockerArgs("rm", "-f", "-v", a.Name)})
	}()
	if _, err := e.run(ctx, cmdSpec{name: e.DockerBin, args: e.dockerArgs(args...), log: log}); err != nil {
		return "", fmt.Errorf("it could not be started: %w", err)
	}
	wait := a.Wait
	if wait <= 0 {
		wait = 2 * time.Minute
	}
	start := time.Now()
	deadline := start.Add(wait)
	for {
		select {
		case <-ctx.Done():
			return "", errors.New("stopped before the app answered")
		case <-time.After(2 * time.Second):
		}
		pc, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, perr := e.run(pc, cmdSpec{name: e.DockerBin, args: e.dockerArgs(append([]string{"exec", a.Name}, probe...)...)})
		cancel()
		if perr == nil {
			return fmt.Sprintf("its health check answered after %ds", int(time.Since(start).Seconds())), nil
		}
		st, _ := e.run(ctx, cmdSpec{name: e.DockerBin, args: e.dockerArgs("inspect", "-f", "{{.State.Running}} {{.State.ExitCode}}", a.Name)})
		if f := strings.Fields(string(st)); len(f) == 2 && f[0] == "false" {
			return "", fmt.Errorf("it stopped (exit code %s)%s", f[1], e.lastLog(a.Name))
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("its health check did not answer within %s%s", wait, e.lastLog(a.Name))
		}
	}
}

// lastLog is the end of a container's output, for a failure message.
func (e *Engine) lastLog(name string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var buf bytes.Buffer
	_, _ = e.run(ctx, cmdSpec{name: e.DockerBin, args: e.dockerArgs("logs", "--tail", "5", name), stdout: &buf, log: NewLog(4 << 10)})
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	if last == "" {
		return ""
	}
	if len(last) > 300 {
		last = last[:300] + "…"
	}
	return ": " + last
}

// safeExtraMount says whether another folder of the app may go into the
// throwaway copy (read only): never the Docker socket, other sockets or
// the whole host.
func safeExtraMount(src, dest string) bool {
	clean := filepath.Clean(src)
	if clean == "/" || strings.HasSuffix(clean, ".sock") || strings.HasSuffix(filepath.Clean(dest), ".sock") {
		return false
	}
	if fi, err := os.Stat(clean); err == nil && fi.Mode()&os.ModeSocket != 0 {
		return false
	}
	return true
}

// RemoveDrillContainers removes throwaway containers a restore test left
// behind (the app was stopped in the middle of one).
func (e *Engine) RemoveDrillContainers(ctx context.Context) {
	b, err := e.run(ctx, cmdSpec{name: e.DockerBin, args: e.dockerArgs("ps", "-aq", "--filter", "label="+DrillLabel)})
	if err != nil {
		return
	}
	if ids := strings.Fields(string(b)); len(ids) > 0 {
		_, _ = e.run(ctx, cmdSpec{name: e.DockerBin, args: e.dockerArgs(append([]string{"rm", "-f", "-v"}, ids...)...)})
	}
}

// RemoveAll deletes a folder and everything in it, making read-only
// folders writable first when a plain delete is refused.
func RemoveAll(dir string) error {
	if err := os.RemoveAll(dir); err == nil {
		return nil
	}
	_ = filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err == nil && fi.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

package server

import (
	"context"
	"errors"
	"github.com/abjelosevic88/pocket-homelab-backups/internal/config"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/abjelosevic88/pocket-homelab-backups/internal/store"
	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
)

// Pocket Core app links (docs/links.md in pocket-homelab-core): another
// Pocket app may read here for a person with a pcx_ token, only within these
// scopes. Every route not listed in linkRoutes stays closed to it.

var linkOffers = []core.Offer{
	{Scope: "jobs:read", Name: "See scheduled jobs", Description: "List the backups, repository checks and prunes this app runs on a schedule, when they ran, how it went and when they run next (admins only)."},
	{Scope: "jobs:run", Name: "Run jobs now", Description: "Start one of those backups, checks or prunes right away (admins only)."},
	{Scope: "backups:read", Name: "See whether the box is backed up", Description: "Read the backup status (healthy or not, when the last good backup was, what needs attention) — what Pocket Hub shows as a tile and Pocket Day notes when a backup failed."},
	{Scope: scopeHomelab, Name: "Read this box's backup runs (admins only)", Description: "Box-wide counts per day and backup job: runs, failed runs, bytes added and time taken, and when a backup or a restore test failed. For admins only. No paths, file names, error messages or personal data."},
}

// scopeHomelab is the admin-only server-wide read (docs/homelab.md in
// pocket-homelab-core): it reaches homelabPath and nothing else, and no other
// scope reaches homelabPath. Core issues it only to admins (the name is
// reserved); handleHomelab checks the introspected role as well.
const (
	scopeHomelab = "homelab:admin-read"
	homelabPath  = "/api/v1/pocket/homelab"
)

// linkUses: Pocket Files is a place backups can be kept.
var linkUses = []core.Use{
	{App: "files", Scopes: []string{"files:read", "files:write"}, Reason: "Keep backups (an encrypted restic repository, or a copy of one) in your Pocket Files"},
}

// capabilities: what Pocket Search, Pocket Day and Pocket Hub may ask here
// (docs/capabilities.md in pocket-homelab-core), answered in capabilities.go.
// Backups are the box's: only an admin gets jobs, sources and runs; anyone
// else gets what /overview already tells them (in the widget) or nothing.
var capabilities = core.Capabilities{
	Search: &core.Searchable{What: "The backup jobs and what they protect, by name (admins only)", Kinds: []string{"job", "source"}, Bangs: []string{"backups", "backup"}},
	Day:    &core.DayFeed{Label: "Backups", One: "backup", Many: "backups", What: "The backups that ran that day, how they went and how much they added (admins only)"},
	Widget: &core.Widget{Title: "Backups", What: "How each backup went last time: failed ones first, then overdue ones"},
}

type linkRoute struct {
	methods string
	path    *regexp.Regexp
	scope   string
}

var linkRoutes = []linkRoute{
	{"GET", regexp.MustCompile(`^/api/v1/auth/me$`), ""},
	{"GET", regexp.MustCompile(`^/api/v1/(overview|widget|changes)$`), "backups:read"},
	// Pocket Monitoring's Jobs tab (docs/jobs.md in pocket-homelab-monitoring)
	{"GET", regexp.MustCompile(`^/api/v1/scheduled-jobs$`), "jobs:read"},
	{"POST", regexp.MustCompile(`^/api/v1/scheduled-jobs/[a-z0-9-]+/run$`), "jobs:run"},
}

var errLinkScope = errors.New("outside the link's scope")

func linkAllows(scopes []string, r *http.Request) bool {
	if r.URL.Path == homelabPath {
		return r.Method == http.MethodGet && hasScope(scopes, scopeHomelab)
	}
	// the homelab scope opens nothing else, not even /auth/me
	rest := make([]string, 0, len(scopes))
	for _, sc := range scopes {
		if sc != scopeHomelab {
			rest = append(rest, sc)
		}
	}
	if len(rest) == 0 {
		return false
	}
	scopes = rest
	if capabilities.LinkAllows(scopes, r) {
		return true
	}
	for _, lr := range linkRoutes {
		if !strings.Contains(" "+lr.methods+" ", " "+r.Method+" ") || !lr.path.MatchString(r.URL.Path) {
			continue
		}
		if lr.scope == "" || hasScope(scopes, lr.scope) {
			return true
		}
	}
	return false
}

func hasScope(scopes []string, want string) bool {
	for _, sc := range scopes {
		if sc == want {
			return true
		}
	}
	return false
}

// linkUser validates a pcx_ token and maps it to the person it acts for;
// the introspection comes back too (its user.role is Core's).
func (s *Server) linkUser(ctx context.Context, tok string, r *http.Request) (*store.User, *core.Introspection, error) {
	in, err := s.core.Introspect(ctx, tok)
	if err != nil {
		return nil, nil, err
	}
	if !in.Active || !in.Delegated() || in.User == nil || in.User.Email == "" {
		return nil, nil, http.ErrNoCookie
	}
	if !linkAllows(strings.Fields(in.Scope), r) {
		return nil, nil, errLinkScope
	}
	s.linkApps.Store(tok, in.App)
	u, err := s.coreIdentityUser(ctx, in)
	return u, in, err
}

func (s *Server) userEmail(ctx context.Context, uid int64) string {
	if u, err := s.store.GetUser(ctx, uid); err == nil {
		return u.Email
	}
	return ""
}

// LinkToken returns a fresh Pocket Files link token for a pocketfiles
// connection, acting for the person who connected it.
func LinkToken(ctx context.Context, cfg *config.Config, st *store.Store, id string) (string, error) {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return "", errors.New("connection id must be a number")
	}
	c, err := st.GetConnection(ctx, n)
	if err != nil {
		return "", err
	}
	if c.Kind != "pocketfiles" || c.ActingUser == nil {
		return "", errors.New("not a Pocket Files connection")
	}
	u, err := st.GetUser(ctx, *c.ActingUser)
	if err != nil {
		return "", errors.New("the person who connected Pocket Files is gone")
	}
	cl := core.New(cfg.CoreURL, core.Options{TokenFile: cfg.DataDir + "/core.token"})
	lt, err := cl.ActAs(ctx, u.Email, "files", "files:read", "files:write")
	if err != nil {
		return "", err
	}
	return lt.AccessToken, nil
}

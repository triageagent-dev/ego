package api

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// An Extension lets a program that embeds ego add to the server without a fork: pages that need no login (a sign-in,
// a provider's callback), routes behind ego's own login and roles, and panels in the sidebar whose code the host
// ships. Nothing here knows what the host does with them.
type Extension struct {
	Name string
	// Open is served without a session at OpenPaths (ServeMux patterns); it is where a host signs a person in.
	Open      http.Handler
	OpenPaths []string
	// Gated is served at GatedPaths behind the login and the role resolution, so Host.Identity and Host.Role answer.
	// The host still decides what each role may do there.
	Gated      http.Handler
	GatedPaths []string
	// Panels are listed in the sidebar; Assets holds the scripts they name, served under /ext/.
	Panels []Panel
	Assets fs.FS
	// Landing is the id of the panel a person lands on when they open the address with no view named, instead of
	// ego's own first page. It is ignored for a person who may not see that panel.
	Landing string
	// Display names a signed-in person for the page's account chip, where the username (an id the host chose) would
	// read badly. Empty keeps the username. Optional.
	Display func(username string) string
	// Lift lists ego views ("usage", "sessions", ...) shown with the host's entries instead of below them, after the
	// entries that are not admin-only and before those that are.
	Lift []string
	// First puts the host's entries (and the Admin toggle) above ego's own views in the sidebar.
	First bool
	// Start runs once, after the stores are open and before the listeners start, with the handle the host keeps.
	Start func(*Host) error
}

// A Panel is one sidebar entry. Script is a path under /ext/ to an ES module whose default export is called as
// (element, context) and may return a function that is called when the panel is left.
type Panel struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Script string `json:"script"`
	// Group puts the entry under a toggle of that name ("admin"); empty lists it with the views.
	Group string `json:"group,omitempty"`
	// Admin shows the entry to ego admins only. It hides the entry, nothing more: the routes the panel calls check
	// the role themselves.
	Admin bool   `json:"admin,omitempty"`
	Icon  string `json:"icon,omitempty"`
}

// Host is what an Extension gets of the server it runs in.
type Host struct {
	secret  string
	revoked *revocations
	roles   *RoleStore
}

// StartSession signs username in: the cookie requireSession accepts, exactly what the GitHub callback sets.
func (h *Host) StartSession(w http.ResponseWriter, username string) {
	setCookie(w, sessionCookieName, mintSessionCookie(username, h.secret), sessionTTL)
}

// EndSession forgets the browser session and revokes its cookie, so a copy of it stops working too.
func (h *Host) EndSession(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil && h.revoked != nil {
		if t, ok := parseToken(c.Value, h.secret); ok && t.Kind == tokenKindSession {
			_ = h.revoked.RevokeToken(t.ID, t.Expiry)
		}
	}
	deleteCookie(w, sessionCookieName)
}

// Identity is the username of a request that carries a valid session. It answers on open paths too, where nothing has
// run requireSession, so a sign-in page can tell a signed-in person from a stranger.
func (h *Host) Identity(r *http.Request) (string, bool) {
	if id, ok := identityFromContext(r.Context()); ok {
		return id.Username, true
	}
	username, _, ok := h.Session(r)
	return username, ok
}

// Session is the browser session a request carries, and when it was started: a host that asks for a recent sign-in
// before a sensitive change reads it here. An API token is not a session and answers false.
func (h *Host) Session(r *http.Request) (username string, started time.Time, ok bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return "", time.Time{}, false
	}
	t, valid := parseToken(c.Value, h.secret)
	if !valid || t.Kind != tokenKindSession || h.revoked.revoked(t) {
		return "", time.Time{}, false
	}
	return t.Username, time.Unix(t.IssuedAt, 0), true
}

// EndAllSessions signs username out everywhere: every session started up to now stops working, and a new sign-in
// works.
func (h *Host) EndAllSessions(username string) error {
	if h.revoked == nil {
		return nil
	}
	return h.revoked.RevokeSubject(username, time.Now())
}

// Access is a request's resolved access level on a gated path.
type Access struct {
	Role    Role
	Admin   bool
	Tenants []string // nil: every tenant
}

// Access is the role ego resolved for the request, the same one its own handlers use. On a path that did not go
// through the login there is none, and the answer is no access, never the open default ego has without a login.
func (h *Host) Access(r *http.Request) Access {
	info, ok := roleInfoFromContext(r.Context())
	if !ok {
		return Access{Role: RoleNone, Tenants: []string{}}
	}
	return Access{Role: info.Role, Admin: info.IsAdmin, Tenants: info.Tenants}
}

// Roles is the role store, nil when ego runs without a login. A host that keeps its own member lists writes the
// bindings of its people here, so ego's tenant limits follow its own records.
func (h *Host) Roles() *RoleStore { return h.roles }

const (
	extAssetsPath = "/ext/"
	extPanelsPath = "/api/ext/panels"
)

var extensionMu sync.Mutex
var registered *Extension

// UseExtension registers the extension the next Serve mounts. It is process-wide and meant to be called once, before
// Serve, by the program's main.
func UseExtension(ext *Extension) error {
	extensionMu.Lock()
	defer extensionMu.Unlock()
	if ext != nil {
		if err := ext.check(); err != nil {
			return err
		}
	}
	registered = ext
	return nil
}

func currentExtension() *Extension {
	extensionMu.Lock()
	defer extensionMu.Unlock()
	return registered
}

func (e *Extension) check() error {
	if (e.Open == nil) != (len(e.OpenPaths) == 0) {
		return fmt.Errorf("extension %q: Open and OpenPaths go together", e.Name)
	}
	if (e.Gated == nil) != (len(e.GatedPaths) == 0) {
		return fmt.Errorf("extension %q: Gated and GatedPaths go together", e.Name)
	}
	seen := map[string]bool{}
	for _, p := range e.Panels {
		if p.ID == "" || p.Label == "" || p.Script == "" {
			return fmt.Errorf("extension %q: a panel needs an id, a label and a script", e.Name)
		}
		if strings.ContainsAny(p.ID, "/?# ") {
			return fmt.Errorf("extension %q: panel id %q has a character a link cannot carry", e.Name, p.ID)
		}
		if seen[p.ID] {
			return fmt.Errorf("extension %q: panel id %q twice", e.Name, p.ID)
		}
		seen[p.ID] = true
		if e.Assets == nil {
			return fmt.Errorf("extension %q: panels name scripts but there are no Assets", e.Name)
		}
		if _, err := fs.Stat(e.Assets, strings.TrimPrefix(p.Script, "/")); err != nil {
			return fmt.Errorf("extension %q: panel %q script %q: %w", e.Name, p.ID, p.Script, err)
		}
	}
	if e.Landing != "" && !seen[e.Landing] {
		return fmt.Errorf("extension %q: landing panel %q is not a panel", e.Name, e.Landing)
	}
	for _, p := range append(slices.Clone(e.OpenPaths), e.GatedPaths...) {
		if p == "/" || strings.HasPrefix(p, extAssetsPath) || strings.HasPrefix(p, "/api/ext/") {
			return fmt.Errorf("extension %q: path %q belongs to ego", e.Name, p)
		}
	}
	return nil
}

// panelsHandler lists the panels the caller may see. An admin-only panel is left out for anyone else rather than
// shown and refused.
func (e *Extension) panelsHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		info := roleInfoOrOpen(r.Context())
		out := make([]Panel, 0, len(e.Panels))
		landing := ""
		for _, p := range e.Panels {
			if p.Admin && !info.IsAdmin {
				continue
			}
			out = append(out, p)
			if p.ID == e.Landing {
				landing = p.ID
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{"panels": out, "landing": landing, "first": e.First, "lift": e.Lift})
	}
}

// mountGated puts what the extension serves behind the login on mux, the one requireSession and withRole wrap.
func (e *Extension) mountGated(mux *http.ServeMux) {
	mux.HandleFunc(extPanelsPath, e.panelsHandler())
	if e.Assets != nil {
		mux.Handle(extAssetsPath, http.StripPrefix(strings.TrimSuffix(extAssetsPath, "/"), newUIFiles(e.Assets)))
	}
	for _, p := range e.GatedPaths {
		mux.Handle(p, e.Gated)
	}
}

// mountOpen puts the sign-in side on top, outside the login.
func (e *Extension) mountOpen(top *http.ServeMux) {
	for _, p := range e.OpenPaths {
		top.Handle(p, e.Open)
	}
}

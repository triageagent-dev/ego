# Embedding ego

A program can run ego and add to it without a fork. Its `main` calls `egocmd.Main` with an `Extension`; every
ego command works as before (`run`, `serve`, `auth`, `mcp`), and `serve` mounts the extension.

```go
package main

import "github.com/triageagent-dev/ego/egocmd"

func main() {
	egocmd.Main(&egocmd.Extension{
		Name:       "console",
		Open:       openHandler,        // no session needed
		OpenPaths:  []string{"/signin", "/signin/callback", "/auth/login", "/auth/logout"},
		Gated:      gatedHandler,       // behind ego's login and roles
		GatedPaths: []string{"/console/"},
		Panels:     []egocmd.Panel{{ID: "keys", Label: "Keys", Script: "keys.js", Group: "admin", Admin: true, Icon: "key"}},
		Assets:     assets,             // fs.FS holding keys.js, served under /ext/
		Start:      func(h *egocmd.Host) error { host = h; return nil },
	})
}
```

## What the host gets

- `Host.StartSession(w, username)` signs a person in with the cookie ego's own login sets; `EndSession(w, r)` ends
  it and revokes the cookie. The username is what role bindings name (subject type `user`).
- `Host.Session(r)` is the browser session a request carries and when it started, for a host that asks for a recent
  sign-in before a sensitive change. `Host.EndAllSessions(username)` signs a person out everywhere.
- `Host.Identity(r)` answers on open paths too. `Host.Access(r)` is the role ego resolved, on gated paths only;
  anywhere else it is no access.
- `Host.Roles()` is the role store. A host that keeps its own member lists writes the bindings of its people there,
  with the tenant limits the member may read, and ego's own views follow.

`serve` refuses to start an extension without `--session-secret`. With `--default-role none`, a signed-in person
with no binding is refused on every gated path, the host's included. ego's `/auth/me` stays ego's; the host serves
`/auth/login` and `/auth/logout` itself when it replaces the GitHub sign-in.

## Panels

A panel is an entry in the sidebar. `Group: "admin"` puts it under the Admin toggle; `Admin: true` lists it to ego
admins only (the routes the panel calls must check the role as well; the list only hides the entry). `Script` names
a file in `Assets`. The browser loads it as an ES module and calls its default export:

```js
export default function (el, ctx) {
  // ctx.baseUrl: where the server is; ctx.navigate('#sessions'): open another view
  el.textContent = 'hello';
  return () => { /* called when the panel is left */ };
}
```

The page's CSP is `script-src 'self'`, so the script must be served by the host under `/ext/`, and it may not
load code from elsewhere. Ids carry no `/`, `?`, `#` or space; the address of a panel is `#ext/<id>`.

`Landing` is the id of the panel a person lands on when they open the address with no view named (ego's own first page
otherwise); a person who may not see that panel gets ego's. `First: true` puts the host's entries and the Admin toggle
above ego's own views in the sidebar. `Lift` names ego views (`["usage"]`) that are listed with the host's entries instead, after the ones that are not admin-only and before those that are. `Display(username)` names a signed-in person for the account chip (`/auth/me`
carries it as `name`); empty keeps the username.

Paths under `/ext/` and `/api/ext/` belong to ego.

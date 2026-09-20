// Package webui embeds and serves the static web_ui assets.
//
// The dashboard app lives under dashboard/. It is embedded at build time so
// the orcha binary is self-contained.
package webui

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed all:dashboard
var dashboardFS embed.FS

// DashboardHandler returns an http.Handler that serves the embedded dashboard
// app. Requests to "/" return dashboard/index.html via http.FileServer.
//
// The dashboard is a single-page app, so its client-side routes are also
// served index.html: "/", "/status/card/<cardId>", "/director/new",
// "/director/<sessionId>", "/agent/<id>". The route table is mirrored below
// as an allowlist (root path plus three prefixes) rather than a generic
// fallback, so requests that match no route and no embedded asset still get a
// genuine 404. Real embedded assets always win over the SPA fallback, and a
// future asset under one of these prefixes keeps serving as a file.
func DashboardHandler() http.Handler {
	sub, err := fs.Sub(dashboardFS, "dashboard")
	if err != nil {
		// Embed paths are validated at build time; a failure here is a bug,
		// not user input.
		panic("webui: dashboard embed missing: " + err.Error())
	}
	assets := http.FS(sub)
	fileServer := http.FileServer(assets)
	indexHTML, err := fs.ReadFile(dashboardFS, "dashboard/index.html")
	if err != nil {
		panic("webui: dashboard index missing: " + err.Error())
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Force JS content-type for .jsx and .js — the stdlib mime table maps
		// these inconsistently across platforms; browsers need a JS-ish type to
		// fetch and execute them via <script type="text/babel">.
		if ext := strings.ToLower(path.Ext(r.URL.Path)); ext == ".jsx" || ext == ".js" {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		}
		if f, openErr := assets.Open(r.URL.Path); openErr == nil {
			f.Close()
			fileServer.ServeHTTP(w, r)
			return
		}
		if isSPARoutePath(r.URL.Path) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(indexHTML)
			return
		}
		fileServer.ServeHTTP(w, r)
	})
}

// isSPARoutePath reports whether the request path is one of the dashboard
// SPA's client-side routes: the root itself, or anything under /status/,
// /director/, or /agent/.
func isSPARoutePath(p string) bool {
	if p == "/" {
		return true
	}
	for _, prefix := range []string{"/status/", "/director/", "/agent/"} {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

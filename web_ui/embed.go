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
func DashboardHandler() http.Handler {
	sub, err := fs.Sub(dashboardFS, "dashboard")
	if err != nil {
		// Embed paths are validated at build time; a failure here is a bug,
		// not user input.
		panic("webui: dashboard embed missing: " + err.Error())
	}
	fileServer := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Force JS content-type for .jsx and .js — the stdlib mime table maps
		// these inconsistently across platforms; browsers need a JS-ish type to
		// fetch and execute them via <script type="text/babel">.
		if ext := strings.ToLower(path.Ext(r.URL.Path)); ext == ".jsx" || ext == ".js" {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		}
		fileServer.ServeHTTP(w, r)
	})
}

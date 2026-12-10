// SPDX-License-Identifier: AGPL-3.0-or-later

package middleware

import (
	"html"
	"net/http"
	"net/url"
	"strings"

	"github.com/tenseleyFlow/shithub/internal/infra/metrics"
)

// AnonSHAWall, when enabled, requires sign-in for git-backed read
// routes pinned to a full object id (/{owner}/{repo}/blob/<sha>/...).
//
// It is an incident switch, off by default. Commit-pinned URLs are an
// effectively unbounded space (every file at every commit) and were
// 97% of what the 2026-12 scraper fetched; once a scraper drives real
// browsers through a large proxy pool, neither the browser challenge
// nor any per-network budget tells it from a visitor. A sign-in
// requirement does. The cost is that signed-out visitors lose commit
// permalinks, which GitHub serves publicly, so leave it off unless a
// crawl is getting through the other gates.
//
// Branch and tag URLs, the repo home page, clone and fetch, and
// signed-in users are unaffected. It must run after OptionalUser and
// ahead of AnonChallenge.
func AnonSHAWall(enabled bool) func(http.Handler) http.Handler {
	if !enabled {
		return func(next http.Handler) http.Handler { return next }
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !anonGitShedApplies(r) || !isObjectIDPinnedPath(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			metrics.AnonSHAWallTotal.Inc()
			writeSHAWall(w, r)
		})
	}
}

// isObjectIDPinnedPath reports whether the ref segment of a
// git-backed read path (the one after the route kind) is a full
// SHA-1 or SHA-256 object id. Abbreviated ids are left alone: a
// branch may be named "deadbeef".
func isObjectIDPinnedPath(p string) bool {
	parts := strings.SplitN(strings.TrimPrefix(p, "/"), "/", 5)
	if len(parts) < 4 {
		return false
	}
	ref := parts[3]
	if len(ref) != 40 && len(ref) != 64 {
		return false
	}
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func writeSHAWall(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Robots-Tag", "noindex")
	h.Add("Vary", "Cookie")
	if !wantsHTML(r) {
		h.Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte("Sign in to view commit-pinned URLs. Branch and tag URLs, and git clone, need no sign-in.\n"))
		}
		return
	}
	h.Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	if r.Method == http.MethodHead {
		return
	}
	login := "/login?" + url.Values{"next": []string{r.URL.RequestURI()}}.Encode()
	_, _ = w.Write([]byte(shaWallHead + html.EscapeString(login) + shaWallTail))
}

const shaWallHead = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="robots" content="noindex"><title>Sign in · shithub</title>
<style>body{font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem;color:#1f2328}h1{margin:0 0 .75rem;font-size:1.25rem}p{margin:.5rem 0}</style>
</head><body>
<h1>Sign in to view this commit</h1>
<p>Links pinned to a specific commit need a signed-in account for now, because of automated scraping. Branches, tags and <code>git clone</code> stay open to everyone.</p>
<p><a href="`

const shaWallTail = `">Sign in</a> to continue to this page.</p>
</body></html>
`

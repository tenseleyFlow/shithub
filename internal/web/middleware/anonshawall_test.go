// SPDX-License-Identifier: AGPL-3.0-or-later

package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	wallSHA1   = "0123456789abcdef0123456789abcdef01234567"
	wallSHA256 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

type wallReq struct {
	method, path, accept string
	user                 *CurrentUser
}

func doWall(enabled bool, q wallReq) (*httptest.ResponseRecorder, bool) {
	reached := false
	h := AnonSHAWall(enabled)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusNoContent)
	}))
	if q.method == "" {
		q.method = http.MethodGet
	}
	if q.accept == "" {
		q.accept = "text/html,application/xhtml+xml"
	}
	req := httptest.NewRequest(q.method, q.path, nil)
	req.Header.Set("Accept", q.accept)
	if q.user != nil {
		req = req.WithContext(WithCurrentUserForTest(req.Context(), *q.user))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec, reached
}

func TestAnonSHAWall_WallsPinnedURLs(t *testing.T) {
	t.Parallel()
	for _, path := range []string{
		"/acme/widgets/commits/" + wallSHA1,
		"/acme/widgets/commit/" + wallSHA1,
		"/acme/widgets/tree/" + wallSHA1,
		"/acme/widgets/tree/" + wallSHA1 + "/internal/web",
		"/acme/widgets/blob/" + wallSHA1 + "/README.md",
		"/acme/widgets/raw/" + wallSHA1 + "/install.sh",
		"/acme/widgets/blame/" + wallSHA1 + "/main.go",
		"/acme/widgets/find/" + wallSHA1,
		"/acme/widgets/blob/" + wallSHA256 + "/README.md",
	} {
		rec, reached := doWall(true, wallReq{path: path})
		if reached || rec.Code != http.StatusForbidden {
			t.Errorf("%s: status %d reached=%v, want a 403 wall", path, rec.Code, reached)
		}
	}
}

func TestAnonSHAWall_HTMLResponse(t *testing.T) {
	t.Parallel()
	path := "/acme/widgets/blob/" + wallSHA1 + `/a"b<c>.md?plain=1&x=<y>`
	rec, _ := doWall(true, wallReq{path: path})
	for header, want := range map[string]string{
		"Content-Type":  "text/html; charset=utf-8",
		"Cache-Control": "no-store",
		"X-Robots-Tag":  "noindex",
	} {
		if got := rec.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	body := rec.Body.String()
	// The sign-in link returns to the requested URL, and nothing
	// from the URL reaches the page unescaped.
	want := `href="/login?next=%2Facme%2Fwidgets%2Fblob%2F` + wallSHA1 + `%2Fa%2522b%253Cc%253E.md%3Fplain%3D1%26x%3D%3Cy%3E"`
	if !strings.Contains(body, "Sign in to view this commit") || !strings.Contains(body, want) {
		t.Errorf("body: %s", body)
	}
	if strings.Contains(body, "<c>") || strings.Contains(body, "<y>") {
		t.Errorf("request path reflected unescaped: %s", body)
	}
}

func TestAnonSHAWall_NonHTMLAndHead(t *testing.T) {
	t.Parallel()
	path := "/acme/widgets/raw/" + wallSHA1 + "/install.sh"
	rec, reached := doWall(true, wallReq{path: path, accept: "*/*"})
	if reached || rec.Code != http.StatusForbidden || rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" ||
		!strings.HasPrefix(rec.Body.String(), "Sign in to view commit-pinned URLs") {
		t.Errorf("curl: status %d type %q body %q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	for _, accept := range []string{"*/*", "text/html"} {
		rec, reached := doWall(true, wallReq{path: path, accept: accept, method: http.MethodHead})
		if reached || rec.Code != http.StatusForbidden || rec.Body.Len() != 0 {
			t.Errorf("HEAD %s: status %d body %d bytes", accept, rec.Code, rec.Body.Len())
		}
	}
}

func TestAnonSHAWall_LeavesOthersAlone(t *testing.T) {
	t.Parallel()
	alice := CurrentUser{ID: 7, Username: "alice"}
	cases := map[string]wallReq{
		"signed-in user":        {path: "/acme/widgets/blob/" + wallSHA1 + "/README.md", user: &alice},
		"branch":                {path: "/acme/widgets/blob/trunk/README.md"},
		"tag":                   {path: "/acme/widgets/tree/v1.2.0"},
		"abbreviated id":        {path: "/acme/widgets/commit/0123abc"},
		"39 hex":                {path: "/acme/widgets/commit/" + wallSHA1[:39]},
		"41 hex":                {path: "/acme/widgets/commit/" + wallSHA1 + "0"},
		"upper-case hex":        {path: "/acme/widgets/commit/" + strings.ToUpper(wallSHA1)},
		"40 non-hex":            {path: "/acme/widgets/tree/" + strings.Repeat("z", 40)},
		"sha deeper in path":    {path: "/acme/widgets/blob/trunk/" + wallSHA1},
		"compare range":         {path: "/acme/widgets/compare/" + wallSHA1 + "..." + wallSHA1},
		"repo home":             {path: "/acme/widgets"},
		"sha-named repo":        {path: "/acme/" + wallSHA1},
		"issues":                {path: "/acme/widgets/issues/" + wallSHA1},
		"post":                  {path: "/acme/widgets/commit/" + wallSHA1, method: http.MethodPost},
		"smart http":            {path: "/acme/widgets.git/info/refs"},
		"explore":               {path: "/explore"},
		"atom feed of a branch": {path: "/acme/widgets/commits/trunk.atom"},
	}
	for name, q := range cases {
		if rec, reached := doWall(true, q); !reached {
			t.Errorf("%s: walled (status %d), want pass-through", name, rec.Code)
		}
	}
}

func TestAnonSHAWall_Disabled(t *testing.T) {
	t.Parallel()
	if rec, reached := doWall(false, wallReq{path: "/acme/widgets/blob/" + wallSHA1 + "/README.md"}); !reached {
		t.Errorf("disabled wall answered %d", rec.Code)
	}
}

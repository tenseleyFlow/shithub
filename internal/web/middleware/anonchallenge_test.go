// SPDX-License-Identifier: AGPL-3.0-or-later

package middleware

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

const challengeTestPath = "/acme/widgets/commits/0123456789abcdef0123456789abcdef01234567"

type challengeFixture struct {
	chain   http.Handler
	reached int
	now     time.Time
}

func newChallengeFixture(cfg AnonChallengeConfig) *challengeFixture {
	f := &challengeFixture{now: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return f.now }
	}
	f.chain = AnonChallenge(cfg)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.reached++
		w.WriteHeader(http.StatusNoContent)
	}))
	return f
}

type challengeReq struct {
	method string
	path   string
	accept string
	ip     string
	cookie string
	user   *CurrentUser
}

func (f *challengeFixture) do(q challengeReq) *httptest.ResponseRecorder {
	if q.method == "" {
		q.method = http.MethodGet
	}
	if q.path == "" {
		q.path = challengeTestPath
	}
	if q.ip == "" {
		q.ip = "203.0.113.7"
	}
	req := httptest.NewRequest(q.method, q.path, nil)
	req.RemoteAddr = q.ip + ":4711"
	if q.accept != "-" {
		if q.accept == "" {
			q.accept = "text/html,application/xhtml+xml"
		}
		req.Header.Set("Accept", q.accept)
	}
	if q.cookie != "" {
		req.Header.Set("Cookie", AnonChallengeCookie+"="+q.cookie)
	}
	if q.user != nil {
		req = req.WithContext(WithCurrentUserForTest(req.Context(), *q.user))
	}
	rec := httptest.NewRecorder()
	f.chain.ServeHTTP(rec, req)
	return rec
}

var challengeTokenRE = regexp.MustCompile(`var t="([0-9]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+)",d=([0-9]+),`)

// solve does what the interstitial's script does: pull the token and
// difficulty out of the page and brute-force the counter.
func solveChallenge(t *testing.T, body string) string {
	t.Helper()
	m := challengeTokenRE.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no challenge token in body: %s", body)
	}
	bits, _ := strconv.Atoi(m[2])
	for i := 0; i < 1<<24; i++ {
		if anonChallengeSolved(m[1], strconv.Itoa(i), bits) {
			return m[1] + "." + strconv.Itoa(i)
		}
	}
	t.Fatal("challenge not solved")
	return ""
}

func TestAnonChallenge_IssuesInterstitialThenAdmitsSolvedCookie(t *testing.T) {
	t.Parallel()
	f := newChallengeFixture(AnonChallengeConfig{Bits: 8, CookieSecure: true})

	rec := f.do(challengeReq{})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (a 5xx is retried by the crawler)", rec.Code)
	}
	if f.reached != 0 {
		t.Fatal("handler ran without a solved challenge")
	}
	for header, want := range map[string]string{
		"Cache-Control": "no-store",
		"X-Robots-Tag":  "noindex",
		"Content-Type":  "text/html; charset=utf-8",
	} {
		if got := rec.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	body := rec.Body.String()
	for _, want := range []string{`"_shithub_bc"`, "; Secure", "Max-Age=604800", `href="/login"`, "<noscript>"} {
		if !strings.Contains(body, want) {
			t.Errorf("interstitial is missing %q", want)
		}
	}

	cookie := solveChallenge(t, body)
	if rec := f.do(challengeReq{cookie: cookie}); rec.Code != http.StatusNoContent || f.reached != 1 {
		t.Fatalf("solved cookie: status %d reached %d, want 204 and 1", rec.Code, f.reached)
	}
	// Same /24, different host: still admitted.
	if rec := f.do(challengeReq{cookie: cookie, ip: "203.0.113.200"}); rec.Code != http.StatusNoContent {
		t.Errorf("same network: status %d, want 204", rec.Code)
	}
}

// TestAnonChallenge_RejectsInvalidCookies covers every way a cookie
// can be wrong. Each must get the interstitial again, never the page.
func TestAnonChallenge_RejectsInvalidCookies(t *testing.T) {
	t.Parallel()
	f := newChallengeFixture(AnonChallengeConfig{Bits: 8, TTL: time.Hour})
	good := solveChallenge(t, f.do(challengeReq{}).Body.String())
	parts := strings.Split(good, ".")

	// A counter that does not satisfy the proof of work.
	unsolved := ""
	for i := 0; ; i++ {
		if !anonChallengeSolved(strings.Join(parts[:3], "."), strconv.Itoa(i), 8) {
			unsolved = strings.Join(parts[:3], ".") + "." + strconv.Itoa(i)
			break
		}
	}
	later := strconv.FormatInt(f.now.Add(48*time.Hour).Unix(), 10)

	cases := map[string]challengeReq{
		"other network":    {cookie: good, ip: "198.51.100.7"},
		"unsolved counter": {cookie: unsolved},
		"forged expiry":    {cookie: later + "." + parts[1] + "." + parts[2] + "." + parts[3]},
		"forged mac":       {cookie: parts[0] + "." + parts[1] + "." + strings.Repeat("A", len(parts[2])) + "." + parts[3]},
		"missing counter":  {cookie: strings.Join(parts[:3], ".")},
		"non-numeric":      {cookie: strings.Join(parts[:3], ".") + ".x"},
		"garbage":          {cookie: "garbage"},
		"oversized":        {cookie: strings.Repeat("9", 400)},
	}
	for name, q := range cases {
		before := f.reached
		rec := f.do(q)
		if f.reached != before || rec.Code != http.StatusOK || !challengeTokenRE.MatchString(rec.Body.String()) {
			t.Errorf("%s: reached handler or no interstitial (status %d)", name, rec.Code)
		}
	}

	f.now = f.now.Add(2 * time.Hour)
	if before := f.reached; f.do(challengeReq{cookie: good}).Code != http.StatusOK || f.reached != before {
		t.Error("expired cookie was admitted")
	}
}

func TestAnonChallenge_KeyIsPerInstance(t *testing.T) {
	t.Parallel()
	a := newChallengeFixture(AnonChallengeConfig{Bits: 8})
	b := newChallengeFixture(AnonChallengeConfig{Bits: 8})
	cookie := solveChallenge(t, a.do(challengeReq{}).Body.String())
	if b.do(challengeReq{cookie: cookie}); b.reached != 0 {
		t.Error("a cookie signed by another process key was admitted")
	}
}

// TestAnonChallenge_Bypasses pins who is never challenged.
func TestAnonChallenge_Bypasses(t *testing.T) {
	t.Parallel()
	alice := CurrentUser{ID: 7, Username: "alice"}
	cases := map[string]challengeReq{
		"signed-in user":    {user: &alice},
		"curl default":      {accept: "*/*"},
		"no accept header":  {accept: "-"},
		"raw download":      {path: "/acme/widgets/raw/trunk/install.sh", accept: "*/*"},
		"atom feed":         {path: "/acme/widgets/commits/trunk.atom"},
		"repo home":         {path: "/acme/widgets"},
		"explore":           {path: "/explore"},
		"issues":            {path: "/acme/widgets/issues/3"},
		"login":             {path: "/login"},
		"post to git route": {method: http.MethodPost},
		"git smart http":    {path: "/acme/widgets.git/info/refs"},
	}
	for name, q := range cases {
		f := newChallengeFixture(AnonChallengeConfig{Bits: 8})
		if rec := f.do(q); rec.Code != http.StatusNoContent || f.reached != 1 {
			t.Errorf("%s: status %d, want pass-through", name, rec.Code)
		}
	}
}

func TestAnonChallenge_ChallengedRoutes(t *testing.T) {
	t.Parallel()
	for _, path := range []string{
		"/acme/widgets/commits/trunk",
		"/acme/widgets/commit/abc1234",
		"/acme/widgets/tree/trunk/internal",
		"/acme/widgets/blob/trunk/README.md",
		"/acme/widgets/blame/trunk/main.go",
		"/acme/widgets/compare/a...b",
		"/acme/widgets/find/trunk",
		"/acme/widgets/raw/trunk/README.md",
	} {
		f := newChallengeFixture(AnonChallengeConfig{Bits: 8})
		if f.do(challengeReq{path: path}); f.reached != 0 {
			t.Errorf("%s: an anonymous HTML request was not challenged", path)
		}
	}
}

func TestAnonChallenge_HeadGetsNoBody(t *testing.T) {
	t.Parallel()
	f := newChallengeFixture(AnonChallengeConfig{Bits: 8})
	rec := f.do(challengeReq{method: http.MethodHead})
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 || f.reached != 0 {
		t.Errorf("HEAD: status %d body %d bytes reached %d", rec.Code, rec.Body.Len(), f.reached)
	}
}

func TestAnonChallenge_DisabledAndClamped(t *testing.T) {
	t.Parallel()
	for _, bits := range []int{0, -1} {
		f := newChallengeFixture(AnonChallengeConfig{Bits: bits})
		if f.do(challengeReq{}); f.reached != 1 {
			t.Errorf("bits=%d should disable the challenge", bits)
		}
	}
	f := newChallengeFixture(AnonChallengeConfig{Bits: 64})
	if body := f.do(challengeReq{}).Body.String(); !strings.Contains(body, ",d=22,") {
		t.Errorf("difficulty was not clamped to 22")
	}
	if strings.Contains(f.do(challengeReq{}).Body.String(), "; Secure") {
		t.Errorf("Secure attribute set without CookieSecure")
	}
}

func TestAnonChallengeSolved(t *testing.T) {
	t.Parallel()
	// SHA-256("a.11") = 00 0f ...: 12 leading zero bits.
	sum := "a"
	var counter string
	for i := 0; ; i++ {
		if anonChallengeSolved(sum, strconv.Itoa(i), 12) {
			counter = strconv.Itoa(i)
			break
		}
	}
	for bits := 0; bits <= 12; bits++ {
		if !anonChallengeSolved(sum, counter, bits) {
			t.Errorf("a 12-bit solution must satisfy %d bits", bits)
		}
	}
	if anonChallengeSolved(sum, "0", 30) {
		t.Error("counter 0 unexpectedly solves 30 bits")
	}
}

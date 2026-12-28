// SPDX-License-Identifier: AGPL-3.0-or-later

package middleware

import (
	"fmt"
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
	f := &challengeFixture{now: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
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
	ua     string
	fetch  string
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
	if q.ua != "" {
		req.Header.Set("User-Agent", q.ua)
	}
	if q.fetch != "" {
		req.Header.Set("Sec-Fetch-Site", q.fetch)
	}
	if q.user != nil {
		req = req.WithContext(WithCurrentUserForTest(req.Context(), *q.user))
	}
	rec := httptest.NewRecorder()
	f.chain.ServeHTTP(rec, req)
	return rec
}

var challengeTokenRE = regexp.MustCompile(`var t="(c\.[0-9]+\.[0-9]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+)",d=([0-9]+),`)

func isInterstitial(rec *httptest.ResponseRecorder) bool {
	return rec.Code == http.StatusOK && challengeTokenRE.MatchString(rec.Body.String())
}

func challengeBits(t *testing.T, body string) int {
	t.Helper()
	m := challengeTokenRE.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no challenge token in body: %s", body)
	}
	b, _ := strconv.Atoi(m[2])
	return b
}

// solveChallenge does what the interstitial's script does: pull the
// token and difficulty out of the page and brute-force the counter.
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

// passCookie extracts the server-set pass from a response.
func passCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == AnonChallengeCookie {
			return c
		}
	}
	t.Fatal("no pass cookie set")
	return nil
}

// solveFrom runs the whole handshake for ip and returns the response
// to the request that presented the solution.
func (f *challengeFixture) solveFrom(t *testing.T, ip string) *httptest.ResponseRecorder {
	t.Helper()
	sol := solveChallenge(t, f.do(challengeReq{ip: ip}).Body.String())
	return f.do(challengeReq{ip: ip, cookie: sol})
}

func TestAnonChallenge_SolveIsExchangedForPass(t *testing.T) {
	t.Parallel()
	f := newChallengeFixture(AnonChallengeConfig{Bits: 8, CookieSecure: true})

	rec := f.do(challengeReq{})
	if rec.Code != http.StatusOK || f.reached != 0 {
		t.Fatalf("status %d reached %d, want a 200 interstitial (a 5xx is retried by the crawler)", rec.Code, f.reached)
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
	for _, want := range []string{`"_shithub_bc"`, "; Secure", "Max-Age=300", `href="/login"`, "<noscript>"} {
		if !strings.Contains(body, want) {
			t.Errorf("interstitial is missing %q", want)
		}
	}

	solved := f.do(challengeReq{cookie: solveChallenge(t, body)})
	if solved.Code != http.StatusNoContent || f.reached != 1 {
		t.Fatalf("solution: status %d reached %d, want the page", solved.Code, f.reached)
	}
	pass := passCookie(t, solved)
	if !pass.HttpOnly || !pass.Secure || pass.SameSite != http.SameSiteLaxMode || pass.MaxAge != 7*24*3600 || pass.Path != "/" {
		t.Errorf("pass cookie attributes: %+v", pass)
	}
	if !strings.HasPrefix(pass.Value, "p.") {
		t.Fatalf("pass value %q", pass.Value)
	}

	// The pass admits this address and its /24 neighbours, and does
	// not mint a new pass each time.
	for _, ip := range []string{"203.0.113.7", "203.0.113.200"} {
		rec := f.do(challengeReq{cookie: pass.Value, ip: ip})
		if rec.Code != http.StatusNoContent {
			t.Errorf("pass from %s: status %d, want 204", ip, rec.Code)
		}
		if len(rec.Result().Cookies()) != 0 {
			t.Errorf("pass from %s: a cookie was set again", ip)
		}
	}
	f.now = f.now.Add(8 * 24 * time.Hour)
	if rec := f.do(challengeReq{cookie: pass.Value}); !isInterstitial(rec) {
		t.Error("expired pass was admitted")
	}
}

// TestAnonChallenge_RejectsInvalidCookies covers every way a cookie
// can be wrong. Each must get the interstitial again, never the page.
func TestAnonChallenge_RejectsInvalidCookies(t *testing.T) {
	t.Parallel()
	f := newChallengeFixture(AnonChallengeConfig{Bits: 8})
	sol := solveChallenge(t, f.do(challengeReq{}).Body.String())
	p := strings.Split(sol, ".") // c, iat, bits, nonce, mac, counter
	token := strings.Join(p[:5], ".")
	pass := passCookie(t, f.do(challengeReq{cookie: sol})).Value
	pp := strings.Split(pass, ".")
	base := f.reached

	unsolved := ""
	for i := 0; ; i++ {
		if !anonChallengeSolved(token, strconv.Itoa(i), 8) {
			unsolved = token + "." + strconv.Itoa(i)
			break
		}
	}
	later := strconv.FormatInt(f.now.Add(30*24*time.Hour).Unix(), 10)
	cases := map[string]challengeReq{
		"solution from another network": {cookie: sol, ip: "198.51.100.7"},
		"pass from another network":     {cookie: pass, ip: "198.51.100.7"},
		"unsolved counter":              {cookie: unsolved},
		"lowered bits":                  {cookie: fmt.Sprintf("c.%s.0.%s.%s.0", p[1], p[3], p[4])},
		"forged issue time":             {cookie: fmt.Sprintf("c.%s.%s.%s.%s.%s", later, p[2], p[3], p[4], p[5])},
		"forged challenge mac":          {cookie: fmt.Sprintf("c.%s.%s.%s.%s.%s", p[1], p[2], p[3], strings.Repeat("A", len(p[4])), p[5])},
		"missing counter":               {cookie: token},
		"non-numeric counter":           {cookie: token + ".x"},
		"forged pass expiry":            {cookie: "p." + later + "." + pp[2]},
		"forged pass mac":               {cookie: "p." + pp[1] + "." + strings.Repeat("A", len(pp[2]))},
		"challenge mac reused as pass":  {cookie: "p." + p[1] + "." + p[4]},
		"garbage":                       {cookie: "garbage"},
		"oversized":                     {cookie: strings.Repeat("9", 400)},
	}
	for name, q := range cases {
		if rec := f.do(q); f.reached != base || !isInterstitial(rec) {
			t.Errorf("%s: reached the handler or got no interstitial (status %d)", name, rec.Code)
			base = f.reached
		}
	}
}

// TestAnonChallenge_SolutionExpires: a challenge must be solved within
// the solve window, so tokens cannot be collected now and used later.
func TestAnonChallenge_SolutionExpires(t *testing.T) {
	t.Parallel()
	f := newChallengeFixture(AnonChallengeConfig{Bits: 8, SolveWindow: time.Minute})
	sol := solveChallenge(t, f.do(challengeReq{}).Body.String())
	f.now = f.now.Add(2 * time.Minute)
	if rec := f.do(challengeReq{cookie: sol}); f.reached != 0 || !isInterstitial(rec) {
		t.Fatal("a stale solution was accepted")
	}
}

func TestAnonChallenge_KeyIsPerInstance(t *testing.T) {
	t.Parallel()
	a := newChallengeFixture(AnonChallengeConfig{Bits: 8})
	b := newChallengeFixture(AnonChallengeConfig{Bits: 8})
	sol := solveChallenge(t, a.do(challengeReq{}).Body.String())
	pass := passCookie(t, a.do(challengeReq{cookie: sol})).Value
	for _, c := range []string{sol, pass} {
		if b.do(challengeReq{cookie: c}); b.reached != 0 {
			t.Error("a cookie signed by another process key was admitted")
		}
	}
}

// TestAnonChallenge_NetworkSolveBudget: a /16 gets a fixed number of
// new solves per window. Past it, valid solutions are refused, while
// passes already issued keep working and other networks are unaffected.
func TestAnonChallenge_NetworkSolveBudget(t *testing.T) {
	t.Parallel()
	f := newChallengeFixture(AnonChallengeConfig{Bits: 4, NetworkSolves: 3, NetworkWindow: 10 * time.Minute})

	var firstPass string
	for i := range 3 {
		rec := f.solveFrom(t, fmt.Sprintf("198.18.%d.9", i))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("solve %d: status %d, want 204", i, rec.Code)
		}
		if i == 0 {
			firstPass = passCookie(t, rec).Value
		}
	}
	reached := f.reached
	over := f.solveFrom(t, "198.18.77.9")
	if f.reached != reached || over.Code != http.StatusOK {
		t.Fatalf("fourth solve in the /16: status %d, handler reached=%v", over.Code, f.reached != reached)
	}
	if !strings.Contains(over.Body.String(), "Too many new visitors from your network") || isInterstitial(over) {
		t.Errorf("over-budget body: %s", over.Body.String())
	}
	if len(over.Result().Cookies()) != 0 || over.Header().Get("X-Robots-Tag") != "noindex" {
		t.Errorf("over-budget response set a cookie or lacks noindex")
	}

	if rec := f.do(challengeReq{ip: "198.18.0.9", cookie: firstPass}); rec.Code != http.StatusNoContent {
		t.Errorf("existing pass in an over-budget network: status %d, want 204", rec.Code)
	}
	if rec := f.solveFrom(t, "198.19.0.9"); rec.Code != http.StatusNoContent {
		t.Errorf("solve from a different /16: status %d, want 204", rec.Code)
	}

	f.now = f.now.Add(11 * time.Minute)
	if rec := f.solveFrom(t, "198.18.78.9"); rec.Code != http.StatusNoContent {
		t.Errorf("solve after the window rolled: status %d, want 204", rec.Code)
	}
}

func TestAnonChallenge_NetworkBudgetDisabled(t *testing.T) {
	t.Parallel()
	f := newChallengeFixture(AnonChallengeConfig{Bits: 4, NetworkSolves: -1})
	for i := range 40 {
		if rec := f.solveFrom(t, fmt.Sprintf("198.18.%d.9", i)); rec.Code != http.StatusNoContent {
			t.Fatalf("solve %d: status %d with the budget disabled", i, rec.Code)
		}
	}
}

// TestAnonChallenge_DifficultyAdapts: bits rise by one when the global
// solve rate reaches the threshold and by one more per doubling, stop
// at MaxBits, and fall back when solving stops.
func TestAnonChallenge_DifficultyAdapts(t *testing.T) {
	t.Parallel()
	f := newChallengeFixture(AnonChallengeConfig{Bits: 4, MaxBits: 6, SolveRateThreshold: 4, NetworkSolves: -1})
	issued := func() int { return challengeBits(t, f.do(challengeReq{ip: "192.0.2.1"}).Body.String()) }
	solves := 0
	solve := func(n int) {
		for range n {
			solves++
			if rec := f.solveFrom(t, fmt.Sprintf("10.%d.%d.1", solves/250, solves%250)); rec.Code != http.StatusNoContent {
				t.Fatalf("solve %d: status %d", solves, rec.Code)
			}
		}
	}

	if got := issued(); got != 4 {
		t.Fatalf("idle: %d bits, want 4", got)
	}
	solve(3)
	if got := issued(); got != 4 {
		t.Errorf("below threshold: %d bits, want 4", got)
	}
	solve(1)
	if got := issued(); got != 5 {
		t.Errorf("at threshold (4/min): %d bits, want 5", got)
	}
	solve(4)
	if got := issued(); got != 6 {
		t.Errorf("at 2x threshold: %d bits, want 6", got)
	}
	solve(24)
	if got := issued(); got != 6 {
		t.Errorf("at 8x threshold: %d bits, want the cap of 6", got)
	}

	// A harder challenge issued during the surge must be solved at
	// its own difficulty even after the rate has dropped.
	hard := f.do(challengeReq{ip: "192.0.2.1"}).Body.String()
	f.now = f.now.Add(3 * time.Minute)
	if got := issued(); got != 4 {
		t.Errorf("after the surge: %d bits, want 4", got)
	}
	if rec := f.do(challengeReq{ip: "192.0.2.1", cookie: solveChallenge(t, hard)}); rec.Code != http.StatusNoContent {
		t.Errorf("solution to the 6-bit challenge: status %d, want 204", rec.Code)
	}
}

func TestAnonChallenge_MaxBitsBelowBaseMeansNoAdaptation(t *testing.T) {
	t.Parallel()
	f := newChallengeFixture(AnonChallengeConfig{Bits: 5, MaxBits: 2, SolveRateThreshold: 1, NetworkSolves: -1})
	for i := range 6 {
		f.solveFrom(t, fmt.Sprintf("10.9.%d.1", i))
	}
	if got := challengeBits(t, f.do(challengeReq{}).Body.String()); got != 5 {
		t.Errorf("%d bits, want the baseline 5", got)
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
	f := newChallengeFixture(AnonChallengeConfig{Bits: 64, MaxBits: 99})
	body := f.do(challengeReq{}).Body.String()
	if got := challengeBits(t, body); got != 22 {
		t.Errorf("difficulty %d, want the clamp of 22", got)
	}
	if strings.Contains(body, "; Secure") {
		t.Errorf("Secure attribute set without CookieSecure")
	}
}

func TestWideNetworkKey(t *testing.T) {
	t.Parallel()
	for ip, want := range map[string]string{
		"87.87.190.125":        "87.87.0.0/16",
		"::ffff:87.87.190.125": "87.87.0.0/16",
		"2001:db8:aa:bb::1":    "2001:db8::/32",
		"not-an-ip":            "not-an-ip",
	} {
		if got := wideNetworkKey(ip); got != want {
			t.Errorf("wideNetworkKey(%q) = %q, want %q", ip, got, want)
		}
	}
}

func TestAnonChallengeSolved(t *testing.T) {
	t.Parallel()
	var counter string
	for i := 0; ; i++ {
		if anonChallengeSolved("a", strconv.Itoa(i), 12) {
			counter = strconv.Itoa(i)
			break
		}
	}
	for bits := 0; bits <= 12; bits++ {
		if !anonChallengeSolved("a", counter, bits) {
			t.Errorf("a 12-bit solution must satisfy %d bits", bits)
		}
	}
	if anonChallengeSolved("a", "0", 30) || anonChallengeSolved("a", "0", -1) || anonChallengeSolved("a", "0", 999) {
		t.Error("unexpected solve")
	}
}

// TestAnonChallenge_RefusesDeclaredHeadless: a client that names a
// headless browser in its User-Agent gets the refusal page with or
// without a valid pass, is never handed a challenge, and never
// reaches the handler. Ordinary browsers and non-challenged requests
// are unaffected.
func TestAnonChallenge_RefusesDeclaredHeadless(t *testing.T) {
	t.Parallel()
	const chrome = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/143.0.0.0 Safari/537.36"
	f := newChallengeFixture(AnonChallengeConfig{Bits: 4})
	pass := passCookie(t, f.solveFrom(t, "203.0.113.7")).Value
	base := f.reached

	for _, ua := range []string{
		"Lightpanda/1.0",
		"lightpanda/2.3 (+bot)",
		"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/143.0.0.0 Safari/537.36",
		"Mozilla/5.0 (Unknown; Linux x86_64) AppleWebKit/538.1 (KHTML, like Gecko) PhantomJS/2.1.1 Safari/538.1",
	} {
		for _, cookie := range []string{"", pass} {
			rec := f.do(challengeReq{ua: ua, cookie: cookie})
			body := rec.Body.String()
			if f.reached != base || rec.Code != http.StatusOK || isInterstitial(rec) ||
				!strings.Contains(body, "Automated browsers are not served here") ||
				rec.Header().Get("X-Robots-Tag") != "noindex" || len(rec.Result().Cookies()) != 0 {
				t.Errorf("%q (pass=%v): status %d, reached=%v, body %.80q", ua, cookie != "", rec.Code, f.reached != base, body)
				base = f.reached
			}
		}
	}
	if rec := f.do(challengeReq{ua: "Lightpanda/1.0", method: http.MethodHead}); rec.Body.Len() != 0 || f.reached != base {
		t.Error("HEAD from a headless UA got a body or reached the handler")
	}

	if rec := f.do(challengeReq{ua: chrome, cookie: pass}); rec.Code != http.StatusNoContent {
		t.Errorf("ordinary browser with a pass: status %d, want 204", rec.Code)
	}
	if rec := f.do(challengeReq{ua: chrome}); !isInterstitial(rec) {
		t.Error("ordinary browser without a cookie should get the challenge")
	}
	// Routes and clients the challenge never applied to stay open.
	alice := CurrentUser{ID: 7, Username: "alice"}
	for name, q := range map[string]challengeReq{
		"repo home":      {ua: "Lightpanda/1.0", path: "/acme/widgets"},
		"non-html fetch": {ua: "Lightpanda/1.0", accept: "*/*"},
		"signed in":      {ua: "Lightpanda/1.0", user: &alice},
	} {
		if rec := f.do(q); rec.Code != http.StatusNoContent {
			t.Errorf("%s: status %d, want pass-through", name, rec.Code)
		}
	}
}

func TestAnonChallenge_AllowHeadless(t *testing.T) {
	t.Parallel()
	f := newChallengeFixture(AnonChallengeConfig{Bits: 4, AllowHeadless: true})
	if rec := f.do(challengeReq{ua: "Lightpanda/1.0"}); !isInterstitial(rec) {
		t.Fatal("with AllowHeadless a headless UA should get the ordinary challenge")
	}
}

// TestAnonChallenge_BrowserUserAgentCannotSkipByAccept: a client that
// claims to be a browser is challenged even when it does not ask for
// HTML. Raw content and clients that claim nothing stay exempt.
func TestAnonChallenge_BrowserUserAgentCannotSkipByAccept(t *testing.T) {
	t.Parallel()
	const chrome = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/154.0.0.0 Safari/537.36"
	challenged := map[string]challengeReq{
		"blob, */*":         {ua: chrome, accept: "*/*", path: "/acme/widgets/blob/trunk/README.md"},
		"tree, */*":         {ua: chrome, accept: "*/*", path: "/acme/widgets/tree/trunk/internal"},
		"commits, */*":      {ua: chrome, accept: "*/*"},
		"commit, no accept": {ua: chrome, accept: "-", path: "/acme/widgets/commit/abc1234"},
		"find, metalink":    {ua: chrome, accept: "*/*,application/metalink4+xml", path: "/acme/widgets/find/trunk"},
	}
	for name, q := range challenged {
		f := newChallengeFixture(AnonChallengeConfig{Bits: 4})
		if rec := f.do(q); f.reached != 0 || !isInterstitial(rec) {
			t.Errorf("%s: status %d reached=%d, want the interstitial", name, rec.Code, f.reached)
		}
	}
	alice := CurrentUser{ID: 7, Username: "alice"}
	open := map[string]challengeReq{
		"raw, browser UA, */*":     {ua: chrome, accept: "*/*", fetch: "cross-site", path: "/acme/widgets/raw/trunk/logo.png"},
		"raw, browser UA, image/*": {ua: chrome, accept: "image/avif,image/webp,*/*", fetch: "same-origin", path: "/acme/widgets/raw/trunk/logo.png"},
		"curl":                     {ua: "curl/8.7.1", accept: "*/*", path: "/acme/widgets/blob/trunk/README.md"},
		"wget":                     {ua: "Wget/1.24.5", accept: "*/*", path: "/acme/widgets/blob/trunk/README.md"},
		"go client":                {ua: "Go-http-client/2.0", accept: "-", path: "/acme/widgets/tree/trunk"},
		"atom, browser UA":         {ua: chrome, accept: "*/*", path: "/acme/widgets/commits/trunk.atom"},
		"signed in":                {ua: chrome, accept: "*/*", user: &alice},
		"repo home":                {ua: chrome, accept: "*/*", path: "/acme/widgets"},
	}
	for name, q := range open {
		f := newChallengeFixture(AnonChallengeConfig{Bits: 4})
		if rec := f.do(q); rec.Code != http.StatusNoContent {
			t.Errorf("%s: status %d, want pass-through", name, rec.Code)
		}
	}
	// A browser asking for raw content as a page is still challenged.
	f := newChallengeFixture(AnonChallengeConfig{Bits: 4})
	if rec := f.do(challengeReq{ua: chrome, path: "/acme/widgets/raw/trunk/README.md"}); !isInterstitial(rec) {
		t.Errorf("raw with Accept: text/html: status %d, want the interstitial", rec.Code)
	}
}

// TestAnonChallenge_RefusesForgedBrowserRaw: raw content is refused
// to a client that claims a browser User-Agent but sends no fetch
// metadata. Real browsers, honest tools and signed-in users get it.
func TestAnonChallenge_RefusesForgedBrowserRaw(t *testing.T) {
	t.Parallel()
	const chrome = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/154.0.0.0 Safari/537.36"
	const raw = "/acme/widgets/raw/trunk/tests/a.snap"
	for name, q := range map[string]challengeReq{
		"*/*":       {ua: chrome, accept: "*/*", path: raw},
		"no accept": {ua: chrome, accept: "-", path: raw},
		"head":      {ua: chrome, accept: "*/*", path: raw, method: http.MethodHead},
	} {
		f := newChallengeFixture(AnonChallengeConfig{Bits: 4})
		rec := f.do(q)
		if f.reached != 0 || rec.Code != http.StatusForbidden || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: status %d reached=%d, want a 403", name, rec.Code, f.reached)
		}
		if q.method == http.MethodHead && rec.Body.Len() != 0 {
			t.Errorf("%s: HEAD got a body", name)
		}
		if q.method == "" && !strings.Contains(rec.Body.String(), "git clone") {
			t.Errorf("%s: body %q", name, rec.Body.String())
		}
	}
	alice := CurrentUser{ID: 7, Username: "alice"}
	for name, q := range map[string]challengeReq{
		"browser, cross-site image": {ua: chrome, accept: "image/avif,*/*", fetch: "cross-site", path: raw},
		"browser, typed url":        {ua: chrome, accept: "*/*", fetch: "none", path: raw},
		"curl":                      {ua: "curl/8.7.1", accept: "*/*", path: raw},
		"no user agent":             {accept: "*/*", path: raw},
		"signed in":                 {ua: chrome, accept: "*/*", path: raw, user: &alice},
		"not raw, not git":          {ua: chrome, accept: "*/*", path: "/acme/widgets"},
	} {
		f := newChallengeFixture(AnonChallengeConfig{Bits: 4})
		if rec := f.do(q); rec.Code != http.StatusNoContent {
			t.Errorf("%s: status %d, want pass-through", name, rec.Code)
		}
	}
	// Asking for HTML is the challenge's business, not this check's.
	f := newChallengeFixture(AnonChallengeConfig{Bits: 4})
	if rec := f.do(challengeReq{ua: chrome, path: raw}); !isInterstitial(rec) {
		t.Errorf("raw with Accept: text/html: status %d, want the interstitial", rec.Code)
	}
	f = newChallengeFixture(AnonChallengeConfig{Bits: 4, AllowBareBrowserRaw: true})
	if rec := f.do(challengeReq{ua: chrome, accept: "*/*", path: raw}); rec.Code != http.StatusNoContent {
		t.Errorf("AllowBareBrowserRaw: status %d, want pass-through", rec.Code)
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later

package middleware

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"math/bits"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tenseleyFlow/shithub/internal/infra/metrics"
	"github.com/tenseleyFlow/shithub/internal/ratelimit"
)

// AnonChallengeCookie carries a solved challenge, and then the pass
// the server exchanges it for.
const AnonChallengeCookie = "_shithub_bc"

// AnonChallengeConfig configures the proof-of-work gate in front of
// anonymous HTML requests to git-backed read routes.
//
// AnonGitShed bounds how much CPU a crawl can take, but it still
// serves the crawler: with every slot busy the box sits at its CPU
// ceiling for as long as the crawl runs, and a shed 503 is retried.
// Asking the client to do a computation in the browser and bring
// back a cookie turns away clients that run no JavaScript before any
// git process starts.
//
// Scrapers that do run a headless browser solve it, once per source
// address. Two things make that expensive rather than free:
//
//   - Difficulty adapts. Every solve is exchanged server-side for a
//     pass cookie, so new solves are countable; when their global
//     rate climbs past SolveRateThreshold the required bits rise.
//   - Each wider network (/16, or /32 for IPv6) has a budget of new
//     solves per window. People solve once a week per browser; a
//     scraper fleet solves thousands of times an hour from the same
//     block.
type AnonChallengeConfig struct {
	// Bits is the baseline number of leading zero bits the solution
	// hash must have. Zero or negative disables the gate.
	Bits int
	// MaxBits caps adaptive difficulty. Values below Bits mean no
	// adaptation.
	MaxBits int
	// SolveRateThreshold is the global new-solve rate per minute
	// above which difficulty starts to rise: +1 bit at the
	// threshold, +1 more for each doubling. Zero means 30.
	SolveRateThreshold int
	// NetworkSolves is how many new solves one wider network may
	// make per NetworkWindow. Zero means 20; negative disables.
	NetworkSolves int
	// NetworkWindow is the budget window. Zero means 10 minutes.
	NetworkWindow time.Duration
	// AllowHeadless lets clients whose User-Agent names a headless
	// browser take the challenge like anyone else. By default they
	// are refused outright: the 2026-12 scraper solved 18-bit
	// challenges at 500 a minute while announcing itself as
	// "Lightpanda/1.0".
	AllowHeadless bool
	// AllowBareBrowserRaw serves raw content to clients that claim a
	// browser User-Agent but send no fetch metadata. By default they
	// are refused: every current browser sends Sec-Fetch-Site on
	// every request, hot-linked images included, and the 2026-12
	// scraper's HTTP library did not.
	AllowBareBrowserRaw bool
	// TTL is how long a pass cookie is honoured.
	TTL time.Duration
	// SolveWindow is how long a challenge may take to solve.
	SolveWindow time.Duration
	// Key signs tokens. Empty means a random per-process key: every
	// restart invalidates outstanding cookies, and browsers silently
	// solve again.
	Key []byte
	// CookieSecure sets the Secure attribute on the cookies.
	CookieSecure bool
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// DefaultAnonChallengeBits is ~8k hashes on average: a fraction of a
// second in a browser.
const DefaultAnonChallengeBits = 13

// maxAnonChallengeBits keeps a misconfiguration from locking every
// signed-out browser into minutes of hashing.
const maxAnonChallengeBits = 22

// AnonChallenge returns the middleware. It must run after
// OptionalUser and RealIP, and ahead of AnonGitShed so that only
// clients which passed the challenge compete for git slots.
func AnonChallenge(cfg AnonChallengeConfig) func(http.Handler) http.Handler {
	if cfg.Bits <= 0 {
		return func(next http.Handler) http.Handler { return next }
	}
	cfg.Bits = min(cfg.Bits, maxAnonChallengeBits)
	cfg.MaxBits = min(max(cfg.MaxBits, cfg.Bits), maxAnonChallengeBits)
	if cfg.SolveRateThreshold <= 0 {
		cfg.SolveRateThreshold = 30
	}
	if cfg.NetworkSolves == 0 {
		cfg.NetworkSolves = 20
	}
	if cfg.NetworkWindow <= 0 {
		cfg.NetworkWindow = 10 * time.Minute
	}
	if cfg.TTL <= 0 {
		cfg.TTL = 7 * 24 * time.Hour
	}
	if cfg.SolveWindow <= 0 {
		cfg.SolveWindow = 5 * time.Minute
	}
	if len(cfg.Key) == 0 {
		cfg.Key = make([]byte, 32)
		if _, err := rand.Read(cfg.Key); err != nil {
			panic("anonchallenge: no entropy: " + err.Error())
		}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	c := &anonChallenger{cfg: cfg, networks: make(map[string]int)}
	metrics.AnonChallengeBits.Set(float64(cfg.Bits))
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !cfg.AllowBareBrowserRaw && forgedBrowserRaw(r) {
				metrics.AnonChallengeTotal.WithLabelValues("forged").Inc()
				writeForgedRaw(w, r)
				return
			}
			if !anonChallengeApplies(r) {
				next.ServeHTTP(w, r)
				return
			}
			if !cfg.AllowHeadless && declaresHeadless(r.UserAgent()) {
				metrics.AnonChallengeTotal.WithLabelValues("automation").Inc()
				writeChallengeStatic(w, r, anonChallengeAutomationPage)
				return
			}
			ip := RealIPFromContext(r.Context(), r)
			network := ratelimit.NetworkKey(ip)
			ck, err := r.Cookie(AnonChallengeCookie)
			if err != nil {
				metrics.AnonChallengeTotal.WithLabelValues("issued").Inc()
				c.writeChallenge(w, r, network)
				return
			}
			switch {
			case c.verifyPass(ck.Value, network):
				metrics.AnonChallengeTotal.WithLabelValues("passed").Inc()
				next.ServeHTTP(w, r)
			case c.verifySolution(ck.Value, network):
				if !c.admitSolve(wideNetworkKey(ip)) {
					metrics.AnonChallengeTotal.WithLabelValues("over_budget").Inc()
					writeChallengeStatic(w, r, anonChallengeBudgetPage)
					return
				}
				metrics.AnonChallengeTotal.WithLabelValues("solved").Inc()
				c.setPass(w, network)
				next.ServeHTTP(w, r)
			default:
				metrics.AnonChallengeTotal.WithLabelValues("rejected").Inc()
				c.writeChallenge(w, r, network)
			}
		})
	}
}

// anonChallengeApplies: anonymous browsers on a git-backed read
// route. A client counts as a browser if it asks for HTML, or if its
// User-Agent claims to be one: the 2026-12 scraper sent a Chrome
// User-Agent with "Accept: */*" to walk through the exemption meant
// for curl. Clients that do neither (curl, wget, feed readers) are
// left to AnonGitShed, as are Atom feeds. So is raw content whenever
// HTML was not asked for: images and downloads hot-linked from other
// sites arrive with a browser User-Agent and no first-party cookie.
func anonChallengeApplies(r *http.Request) bool {
	if !anonGitShedApplies(r) {
		return false
	}
	if strings.HasSuffix(r.URL.Path, ".atom") {
		return false
	}
	if wantsHTML(r) {
		return true
	}
	return strings.HasPrefix(r.UserAgent(), "Mozilla/") && !isRawPath(r.URL.Path)
}

// forgedBrowserRaw: an anonymous raw request that claims to be a
// browser, is not asking for a page (those are challenged), and
// carries no fetch metadata.
func forgedBrowserRaw(r *http.Request) bool {
	return anonGitShedApplies(r) && isRawPath(r.URL.Path) &&
		strings.HasPrefix(r.UserAgent(), "Mozilla/") && !wantsHTML(r) &&
		r.Header.Get("Sec-Fetch-Site") == ""
}

func writeForgedRaw(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Robots-Tag", "noindex")
	w.WriteHeader(http.StatusForbidden)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte("Raw files are not served to automated clients posing as browsers. Use git clone, or sign in.\n"))
	}
}

// isRawPath matches /{owner}/{repo}/raw/...
func isRawPath(p string) bool {
	parts := strings.SplitN(strings.TrimPrefix(p, "/"), "/", 4)
	return len(parts) == 4 && parts[2] == "raw"
}

// headlessMarkers are User-Agent substrings (lower case) by which
// headless browsers announce themselves. Trivial to forge away, and
// free to check for as long as a scraper does not bother.
var headlessMarkers = []string{"lightpanda", "headlesschrome", "phantomjs"}

func declaresHeadless(ua string) bool {
	ua = strings.ToLower(ua)
	for _, m := range headlessMarkers {
		if strings.Contains(ua, m) {
			return true
		}
	}
	return false
}

// wideNetworkKey masks ip to /16 (IPv4) or /32 (IPv6): the unit the
// solve budget is counted in. An unparseable ip is its own key.
func wideNetworkKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	n := 32
	if addr.Is4() {
		n = 16
	}
	p, err := addr.Prefix(n)
	if err != nil {
		return ip
	}
	return p.String()
}

type anonChallenger struct {
	cfg AnonChallengeConfig

	mu sync.Mutex
	// Global new-solve rate: counts for the current and previous
	// minute, blended into a sliding estimate.
	minute     int64
	solvesThis int
	solvesPrev int
	// Per-wide-network new solves in the current budget window.
	networkWindow int64
	networks      map[string]int
}

// rateLocked returns the estimated new solves per minute. Caller
// holds mu and has called rollLocked.
func (c *anonChallenger) rateLocked(now time.Time) int {
	elapsed := float64(now.Unix()%60) / 60
	return c.solvesThis + int(float64(c.solvesPrev)*(1-elapsed))
}

func (c *anonChallenger) rollLocked(now time.Time) {
	m := now.Unix() / 60
	switch m {
	case c.minute:
	case c.minute + 1:
		c.solvesPrev, c.solvesThis = c.solvesThis, 0
	default:
		c.solvesPrev, c.solvesThis = 0, 0
	}
	c.minute = m
	if w := now.UnixNano() / int64(c.cfg.NetworkWindow); w != c.networkWindow {
		c.networkWindow = w
		clear(c.networks)
	}
}

// currentBits is the difficulty handed to the next challenge: the
// baseline, plus one bit once the global solve rate reaches the
// threshold and one more for each doubling beyond it.
func (c *anonChallenger) currentBits() int {
	now := c.cfg.Now()
	c.mu.Lock()
	c.rollLocked(now)
	rate := c.rateLocked(now)
	c.mu.Unlock()
	b := c.cfg.Bits
	if rate >= c.cfg.SolveRateThreshold {
		b += bits.Len(uint(rate / c.cfg.SolveRateThreshold))
	}
	b = min(b, c.cfg.MaxBits)
	metrics.AnonChallengeBits.Set(float64(b))
	return b
}

// admitSolve records one new solve from wide and reports whether the
// network is still within its budget. Over-budget solves still count
// toward the global rate: they are exactly the load difficulty should
// respond to.
func (c *anonChallenger) admitSolve(wide string) bool {
	now := c.cfg.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rollLocked(now)
	c.solvesThis++
	if c.cfg.NetworkSolves < 0 {
		return true
	}
	c.networks[wide]++
	return c.networks[wide] <= c.cfg.NetworkSolves
}

func (c *anonChallenger) mac(parts ...string) string {
	m := hmac.New(sha256.New, c.cfg.Key)
	m.Write([]byte(strings.Join(parts, "|")))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func macEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// A challenge token is "c.<issued unix>.<bits>.<nonce>.<mac>"; the
// client appends ".<counter>". The MAC covers the issue time, the
// difficulty, the nonce and the client network, so none of them can
// be chosen by the client.
func (c *anonChallenger) newChallenge(network string) (string, int) {
	var nonce [12]byte
	_, _ = rand.Read(nonce[:])
	b := c.currentBits()
	iat := strconv.FormatInt(c.cfg.Now().Unix(), 10)
	bs := strconv.Itoa(b)
	n := base64.RawURLEncoding.EncodeToString(nonce[:])
	return "c." + iat + "." + bs + "." + n + "." + c.mac("c", iat, bs, n, network), b
}

// verifySolution accepts a solved challenge that was issued to this
// network within SolveWindow.
func (c *anonChallenger) verifySolution(cookie, network string) bool {
	if len(cookie) > 180 {
		return false
	}
	parts := strings.Split(cookie, ".")
	if len(parts) != 6 || parts[0] != "c" {
		return false
	}
	iat, bs, nonce, mac, counter := parts[1], parts[2], parts[3], parts[4], parts[5]
	if !macEqual(mac, c.mac("c", iat, bs, nonce, network)) {
		return false
	}
	iatUnix, err := strconv.ParseInt(iat, 10, 64)
	if err != nil || c.cfg.Now().Unix()-iatUnix > int64(c.cfg.SolveWindow/time.Second) {
		return false
	}
	b, err := strconv.Atoi(bs)
	if err != nil {
		return false
	}
	if _, err := strconv.ParseUint(counter, 10, 64); err != nil {
		return false
	}
	token := cookie[:len(cookie)-len(counter)-1]
	return anonChallengeSolved(token, counter, b)
}

// A pass is "p.<expiry unix>.<mac>", bound to the client network.
func (c *anonChallenger) setPass(w http.ResponseWriter, network string) {
	exp := strconv.FormatInt(c.cfg.Now().Add(c.cfg.TTL).Unix(), 10)
	// Secure follows session.secure, which is off only for plain-HTTP dev.
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124: see above
		Name:     AnonChallengeCookie,
		Value:    "p." + exp + "." + c.mac("p", exp, network),
		Path:     "/",
		MaxAge:   int(c.cfg.TTL / time.Second),
		HttpOnly: true,
		Secure:   c.cfg.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
}

func (c *anonChallenger) verifyPass(cookie, network string) bool {
	if len(cookie) > 100 {
		return false
	}
	parts := strings.Split(cookie, ".")
	if len(parts) != 3 || parts[0] != "p" {
		return false
	}
	if !macEqual(parts[2], c.mac("p", parts[1], network)) {
		return false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	return err == nil && c.cfg.Now().Unix() <= exp
}

// anonChallengeSolved reports whether SHA-256(token "." counter) has
// at least bits leading zero bits.
func anonChallengeSolved(token, counter string, bits int) bool {
	if bits < 0 || bits > 256 {
		return false
	}
	sum := sha256.Sum256([]byte(token + "." + counter))
	i := 0
	for ; bits >= 8; bits -= 8 {
		if sum[i] != 0 {
			return false
		}
		i++
	}
	return bits == 0 || sum[i]>>(8-bits) == 0
}

func challengeHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Robots-Tag", "noindex")
	h.Add("Vary", "Cookie")
}

// writeChallenge serves the interstitial. It is a 200 on purpose: the
// crawler this exists for retries 5xx responses, and a 200 gives it
// nothing to retry. noindex keeps it out of search results.
func (c *anonChallenger) writeChallenge(w http.ResponseWriter, r *http.Request, network string) {
	challengeHeaders(w)
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	secure := ""
	if c.cfg.CookieSecure {
		secure = "; Secure"
	}
	token, b := c.newChallenge(network)
	// The only request-derived input is the client network, and it
	// reaches the page solely inside an HMAC; every argument is
	// base64url, digits, or a constant.
	_, _ = fmt.Fprintf(w, anonChallengePage, //nolint:gosec // G705: see above
		token, b, AnonChallengeCookie, int(c.cfg.SolveWindow/time.Second), secure)
}

// writeChallengeStatic answers with one of the fixed refusal pages:
// a valid solve from a network past its budget, or a self-declared
// headless browser. Also a 200, for the same reason.
func writeChallengeStatic(w http.ResponseWriter, r *http.Request, page string) {
	challengeHeaders(w)
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(page))
	}
}

// anonChallengePage args: token, bits, cookie name, max-age, secure
// attribute. The retry counter in sessionStorage stops a reload loop
// when cookies are blocked.
const anonChallengePage = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="robots" content="noindex"><title>One moment · shithub</title>
<style>body{font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem;color:#1f2328}h1{margin:0 0 .75rem;font-size:1.25rem}p{margin:.5rem 0}</style>
</head><body>
<h1>Checking your browser…</h1>
<p id="m">This can take a few seconds and happens once. It keeps automated scrapers from overloading shithub.</p>
<noscript><p>Viewing repository history while signed out needs JavaScript. <a href="/login">Sign in</a> to skip this check.</p></noscript>
<p><a href="/login">Sign in</a> to skip this check.</p>
<script>
(async function(){
var t=%q,d=%d,m=document.getElementById("m");
function fail(s){m.textContent=s}
var tries=0;try{tries=+sessionStorage.getItem("bc")||0;sessionStorage.setItem("bc",tries+1)}catch(e){}
if(tries>2){fail("Your browser did not keep the verification cookie. Enable cookies for this site, or sign in.");return}
if(!window.crypto||!crypto.subtle){fail("This browser cannot run the check. Sign in to continue.");return}
function ok(b){var v=new Uint8Array(b),n=d,k=0;for(;n>=8;n-=8){if(v[k++])return false}return n===0||(v[k]>>(8-n))===0}
var e=new TextEncoder(),i=0;
for(;;i++){if(ok(await crypto.subtle.digest("SHA-256",e.encode(t+"."+i))))break}
document.cookie=%q+"="+t+"."+i+"; Path=/; Max-Age=%d; SameSite=Lax%s";
location.reload();
})();
</script>
</body></html>
`

const anonChallengeBudgetPage = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="robots" content="noindex"><title>Busy · shithub</title>
<style>body{font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem;color:#1f2328}h1{margin:0 0 .75rem;font-size:1.25rem}p{margin:.5rem 0}</style>
</head><body>
<h1>Too many new visitors from your network</h1>
<p>shithub is limiting signed-out browsing from your network because of automated scraping. Try again in a few minutes.</p>
<p><a href="/login">Sign in</a> to continue now.</p>
</body></html>
`

const anonChallengeAutomationPage = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="robots" content="noindex"><title>Automated browser · shithub</title>
<style>body{font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem;color:#1f2328}h1{margin:0 0 .75rem;font-size:1.25rem}p{margin:.5rem 0}</style>
</head><body>
<h1>Automated browsers are not served here</h1>
<p>Repository pages are not available to headless browsers while signed out. To read a repository's contents and history, <code>git clone</code> it.</p>
<p><a href="/login">Sign in</a> to browse.</p>
</body></html>
`

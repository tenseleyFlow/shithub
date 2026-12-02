// SPDX-License-Identifier: AGPL-3.0-or-later

package middleware

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tenseleyFlow/shithub/internal/infra/metrics"
	"github.com/tenseleyFlow/shithub/internal/ratelimit"
)

// AnonChallengeCookie carries a solved challenge.
const AnonChallengeCookie = "_shithub_bc"

// AnonChallengeConfig configures the proof-of-work gate in front of
// anonymous HTML requests to git-backed read routes.
//
// AnonGitShed bounds how much CPU a crawl can take, but it still
// serves the crawler: with every slot busy the box sits at its CPU
// ceiling for as long as the crawl runs, and a shed 503 is retried.
// The 2026-12 scraper (150k addresses in 20 minutes, one request
// each) keeps no cookies and runs no JavaScript, so asking the client
// to do a small computation in the browser and bring back a cookie
// turns it away before any git process starts, at the cost of one
// HMAC and one SHA-256 per request. A real browser solves it once,
// in well under a second, and does not see it again until the cookie
// expires or its network changes.
type AnonChallengeConfig struct {
	// Bits is the number of leading zero bits the solution hash must
	// have. Zero or negative disables the gate.
	Bits int
	// TTL is how long a solved cookie is honoured.
	TTL time.Duration
	// Key signs challenge tokens. Empty means a random per-process
	// key: every restart invalidates outstanding cookies, and
	// browsers silently solve again.
	Key []byte
	// CookieSecure sets the Secure attribute on the cookie.
	CookieSecure bool
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// DefaultAnonChallengeBits is ~8k hashes on average: a fraction of a
// second in a browser. The point is to require a JavaScript engine
// and a cookie jar per client network, not to be expensive.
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
	if cfg.Bits > maxAnonChallengeBits {
		cfg.Bits = maxAnonChallengeBits
	}
	if cfg.TTL <= 0 {
		cfg.TTL = 7 * 24 * time.Hour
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
	c := &anonChallenger{cfg: cfg}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !anonChallengeApplies(r) {
				next.ServeHTTP(w, r)
				return
			}
			network := ratelimit.NetworkKey(RealIPFromContext(r.Context(), r))
			if ck, err := r.Cookie(AnonChallengeCookie); err == nil {
				if c.verify(ck.Value, network) {
					metrics.AnonChallengeTotal.WithLabelValues("passed").Inc()
					next.ServeHTTP(w, r)
					return
				}
				metrics.AnonChallengeTotal.WithLabelValues("rejected").Inc()
			} else {
				metrics.AnonChallengeTotal.WithLabelValues("issued").Inc()
			}
			c.writeChallenge(w, r, network)
		})
	}
}

// anonChallengeApplies: anonymous browsers asking for an HTML page on
// a git-backed read route. Clients that do not ask for HTML (curl,
// raw downloads, feed readers) are left to AnonGitShed, as are Atom
// feeds whatever their Accept header says.
func anonChallengeApplies(r *http.Request) bool {
	if !anonGitShedApplies(r) {
		return false
	}
	if strings.HasSuffix(r.URL.Path, ".atom") {
		return false
	}
	return wantsHTML(r)
}

type anonChallenger struct {
	cfg AnonChallengeConfig
}

// A token is "<expiry unix>.<nonce>.<mac>", where the MAC covers the
// expiry, the nonce and the client network. The cookie is the token
// plus ".<counter>". Nothing is stored server-side.
func (c *anonChallenger) newToken(network string) string {
	var nonce [12]byte
	_, _ = rand.Read(nonce[:])
	exp := strconv.FormatInt(c.cfg.Now().Add(c.cfg.TTL).Unix(), 10)
	n := base64.RawURLEncoding.EncodeToString(nonce[:])
	return exp + "." + n + "." + c.mac(exp, n, network)
}

func (c *anonChallenger) mac(exp, nonce, network string) string {
	m := hmac.New(sha256.New, c.cfg.Key)
	m.Write([]byte(exp + "|" + nonce + "|" + network))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (c *anonChallenger) verify(cookie, network string) bool {
	// Bound the work an attacker can make us do on a junk cookie.
	if len(cookie) > 160 {
		return false
	}
	parts := strings.Split(cookie, ".")
	if len(parts) != 4 {
		return false
	}
	exp, nonce, mac, counter := parts[0], parts[1], parts[2], parts[3]
	want := c.mac(exp, nonce, network)
	if subtle.ConstantTimeCompare([]byte(mac), []byte(want)) != 1 {
		return false
	}
	expUnix, err := strconv.ParseInt(exp, 10, 64)
	if err != nil || c.cfg.Now().Unix() > expUnix {
		return false
	}
	if _, err := strconv.ParseUint(counter, 10, 64); err != nil {
		return false
	}
	token := cookie[:len(cookie)-len(counter)-1]
	return anonChallengeSolved(token, counter, c.cfg.Bits)
}

// anonChallengeSolved reports whether SHA-256(token "." counter) has
// at least bits leading zero bits.
func anonChallengeSolved(token, counter string, bits int) bool {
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

// writeChallenge serves the interstitial. It is a 200 on purpose: the
// crawler this exists for retries 5xx responses, and a 200 gives it
// nothing to retry. noindex keeps it out of search results.
func (c *anonChallenger) writeChallenge(w http.ResponseWriter, r *http.Request, network string) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Robots-Tag", "noindex")
	h.Add("Vary", "Cookie")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	secure := ""
	if c.cfg.CookieSecure {
		secure = "; Secure"
	}
	// The only request-derived input is the client network, and it
	// reaches the page solely inside an HMAC; every argument is
	// base64url, digits, or a constant.
	_, _ = fmt.Fprintf(w, anonChallengePage, //nolint:gosec // G705: see above
		c.newToken(network), c.cfg.Bits, AnonChallengeCookie, int(c.cfg.TTL/time.Second), secure)
}

// anonChallengePage args: token, bits, cookie name, max-age, secure
// attribute. Every argument is server-generated from a URL-safe
// alphabet, so no escaping is needed. The retry counter in
// sessionStorage stops a reload loop when cookies are blocked.
const anonChallengePage = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="robots" content="noindex"><title>One moment · shithub</title>
<style>body{font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem;color:#1f2328}h1{margin:0 0 .75rem;font-size:1.25rem}p{margin:.5rem 0}</style>
</head><body>
<h1>Checking your browser…</h1>
<p id="m">This takes a moment and happens once. It keeps automated scrapers from overloading shithub.</p>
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

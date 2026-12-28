package credplugins

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strconv"
	"sync"
	"time"
)

// An installation access token lives an hour. A lookup reuses the one it
// made last for the same installation, app, API URL and private key, as
// long as enough of that hour is left for whatever it was looked up for,
// instead of asking GitHub for a new one each time: a token used within
// seconds of being made is the one GitHub sometimes answers 404 for, and
// sites that sync many projects on every launch otherwise make one per
// sync. Tokens are kept in this process's memory only, never stored.
const (
	// githubTokenLifetime is how long GitHub keeps a token, and the most
	// this process trusts a token's own expires_at for, in case GitHub's
	// clock is ahead of this one.
	githubTokenLifetime = time.Hour
	// githubTokenNeedDefault is what must be left of a token for a lookup
	// without a job timeout: the job may hold the token for as long as it
	// runs, and before tokens were reused it always had the whole hour.
	githubTokenNeedDefault = 30 * time.Minute
	// A job with a timeout needs the token for that long, plus the slack,
	// but never less than the minimum: a project sync uses it at once, and
	// its git step retries for about half a minute. A token is never
	// reused for more than the maximum, which keeps a few minutes of reuse
	// for jobs whose timeout is longer than a token lives.
	githubTokenSlack   = 5 * time.Minute
	githubTokenNeedMin = 10 * time.Minute
	githubTokenNeedMax = 55 * time.Minute
)

// githubNow is time.Now, replaced by the tests.
var githubNow = time.Now

var githubTokens = &githubTokenCache{entries: map[string]*githubTokenEntry{}}

type githubTokenCache struct {
	mu      sync.Mutex
	entries map[string]*githubTokenEntry
}

// githubTokenEntry is the last token of one key. Its turn is held while a
// new one is made, so lookups that need one together make one between
// them; one whose context ends stops waiting for it. A lookup the kept
// token is good enough for takes it without waiting for the turn. users
// counts the lookups that hold or wait for the turn: an entry nobody uses,
// whose token has expired, is dropped. users, token and expires are read
// and written under the cache's lock.
type githubTokenEntry struct {
	turn    chan struct{}
	users   int
	token   any
	expires time.Time
}

// githubTokenKey identifies what a token was made with. It covers every
// input that decides the token, the private key included (as a digest), so
// two credentials that differ in any of them never share one, and an
// edited credential gets a new token at once.
func githubTokenKey(base, appID string, installID int64, key string) string {
	h := sha256.New()
	for _, f := range []string{base, appID, strconv.FormatInt(installID, 10), key} {
		_ = binary.Write(h, binary.BigEndian, uint64(len(f)))
		h.Write([]byte(f))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// githubTokenNeed is how much of a token's life must be left for a lookup
// to reuse it.
func githubTokenNeed(env Env) time.Duration {
	if env.JobTimeout <= 0 {
		return githubTokenNeedDefault
	}
	// Compared in seconds first, so that no timeout overflows a Duration.
	if env.JobTimeout >= int64(githubTokenNeedMax/time.Second) {
		return githubTokenNeedMax
	}
	need := time.Duration(env.JobTimeout)*time.Second + githubTokenSlack
	return min(max(need, githubTokenNeedMin), githubTokenNeedMax)
}

// githubTokenExpiry is when a token GitHub made, asked for at start,
// expires: its expires_at, but no later than an hour after start. Zero if
// GitHub gave none that parses, and then the token is not reused.
func githubTokenExpiry(j any, start time.Time) time.Time {
	m, ok := j.(map[string]any)
	if !ok {
		return time.Time{}
	}
	s, ok := m["expires_at"].(string)
	if !ok {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return minTime(t, start.Add(githubTokenLifetime))
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// get returns key's token if at least need of its life is left, and
// otherwise one mint makes, which it keeps if mint says when it expires.
// While a mint runs, the old token stays for lookups it is good enough
// for. A failed mint keeps nothing and drops the old token: GitHub
// refusing a new one may mean it revoked the old one too.
func (c *githubTokenCache) get(ctx context.Context, key string, need time.Duration, mint func() (any, time.Time, error)) (any, error) {
	now := githubNow()
	c.mu.Lock()
	for k, e := range c.entries {
		if e.users == 0 && !e.expires.After(now) {
			delete(c.entries, k)
		}
	}
	e := c.entries[key]
	if e == nil {
		e = &githubTokenEntry{turn: make(chan struct{}, 1)}
		c.entries[key] = e
	}
	if tok, ok := e.usable(now, need); ok {
		c.mu.Unlock()
		return tok, nil
	}
	e.users++
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		e.users--
		c.mu.Unlock()
	}()

	select {
	case e.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-e.turn }()
	// The lookup that had the turn before may have made one.
	c.mu.Lock()
	tok, ok := e.usable(githubNow(), need)
	c.mu.Unlock()
	if ok {
		return tok, nil
	}
	tok, expires, err := mint()
	c.mu.Lock()
	defer c.mu.Unlock()
	e.token, e.expires = nil, time.Time{}
	if err != nil {
		return nil, err
	}
	if expires.After(githubNow()) {
		e.token, e.expires = tok, expires
	}
	return tok, nil
}

// usable is e's token, if at least need of its life is left at now. The
// caller holds the cache's lock.
func (e *githubTokenEntry) usable(now time.Time, need time.Duration) (any, bool) {
	if e.token != nil && e.expires.Sub(now) >= need {
		return e.token, true
	}
	return nil, false
}

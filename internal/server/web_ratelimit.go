package server

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	loginMaxFailures = 5
	loginWindow      = 15 * time.Minute
	loginMaxEntries  = 10000
)

// loginLimiter counts failed logins per key within a window. In memory and
// bounded: expired entries are pruned, and the map never exceeds
// loginMaxEntries.
type loginLimiter struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[string]*loginEntry
}

type loginEntry struct {
	count int
	first time.Time // start of the current window
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{now: time.Now, entries: map[string]*loginEntry{}}
}

// loginKey identifies a login attempt by client IP and normalized username.
func loginKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return host + "|" + truncate(NormalizeUsername(r.FormValue("username")), 64)
}

// truncate cuts s to at most n bytes without splitting a UTF-8 sequence.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}

// blocked reports whether key has used up its failures in the window.
func (l *loginLimiter) blocked(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.entries[key]
	if !ok {
		return false
	}
	if l.now().Sub(e.first) >= loginWindow {
		delete(l.entries, key)
		return false
	}
	return e.count >= loginMaxFailures
}

// fail records a failed login for key.
func (l *loginLimiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	e, ok := l.entries[key]
	if ok && now.Sub(e.first) >= loginWindow {
		ok = false
	}
	if !ok {
		if len(l.entries) >= loginMaxEntries {
			l.prune(now)
		}
		if len(l.entries) >= loginMaxEntries {
			return // still full of live entries: drop rather than grow
		}
		e = &loginEntry{first: now}
		l.entries[key] = e
	}
	e.count++
}

// reset forgets key after a successful login.
func (l *loginLimiter) reset(key string) {
	l.mu.Lock()
	delete(l.entries, key)
	l.mu.Unlock()
}

func (l *loginLimiter) prune(now time.Time) {
	for k, e := range l.entries {
		if now.Sub(e.first) >= loginWindow {
			delete(l.entries, k)
		}
	}
}

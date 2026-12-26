// SPDX-License-Identifier: AGPL-3.0-or-later

package risk

import (
	"crypto/sha256"
	"encoding/binary"
	"maps"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/is7qin/c3api/internal/domain"
)

const maxSessionBytes = 256

func validSession(s string) bool {
	if len(s) == 0 || len(s) > maxSessionBytes || !utf8.ValidString(s) || strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return false
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return false
	}
	for _, prefix := range [...]string{"ck-", "mk-", "sk-", "rk-", "rt-", "eyJ", "AIza", "ya29.", "Bearer ", "Basic "} {
		if len(trimmed) >= len(prefix) && strings.EqualFold(trimmed[:len(prefix)], prefix) {
			return false
		}
	}
	return true
}

type sessionID [sha256.Size]byte

// The fixed-width key id scopes the digest; the alias used to supply the
// session is for display, not part of its identity. Inputs are already bounded.
func digest(keyID int64, session string) sessionID {
	var buf [8 + maxSessionBytes]byte
	binary.BigEndian.PutUint64(buf[:], uint64(keyID))
	n := copy(buf[8:], session)
	return sha256.Sum256(buf[:8+n])
}

type mark struct{ first, until int64 } // Unix microseconds, exact in Redis scores

// One causal watermark for all rejections, never a pointer back to the view.
type watermark struct {
	epoch string
	rev   int64
}

type view struct {
	seen      *watermark
	policy    domain.RiskPolicy
	activated time.Time
	marks     int // occupancy, including expired entries until purge
	shards    [256]map[sessionID]mark
}

// CanObserve is a cheap preflight before extracting any rejection metadata.
func (e *Engine) CanObserve() bool {
	if e == nil || e.closed.Load() {
		return false
	}
	mode := e.view.Load().policy.Mode
	return mode == "observe" || mode == "enforce"
}

// Enforcing reports the policy mode, even when there are no marks.
func (e *Engine) Enforcing() bool {
	return e != nil && e.view.Load().policy.Mode == "enforce"
}

// Identity is safe to reuse for one connection. It contains no session text,
// policy, mark or timing evidence. The zero value never matches.
type Identity struct {
	keyID int64
	id    sessionID
}

func Verify(keyID int64, session string) Identity {
	if keyID <= 0 || !validSession(session) {
		return Identity{}
	}
	return Identity{keyID, digest(keyID, session)}
}

// Lookup borrows a single immutable publication for one pricing decision.
// Never retain it on the request or connection.
type Lookup struct {
	v            *view
	started, now int64
}

func (e *Engine) Lookup(started, now time.Time) (Lookup, bool) {
	if e == nil {
		return Lookup{}, false
	}
	v := e.view.Load()
	if v == nil || v.policy.Mode != "enforce" || v.marks == 0 || !started.After(v.activated) || started.After(now) {
		return Lookup{}, false
	}
	return Lookup{v, started.UnixMicro(), now.UnixMicro()}, true
}

func (q Lookup) Match(keyID int64, identity Identity) bool {
	if q.v == nil || keyID <= 0 || keyID != identity.keyID {
		return false
	}
	id := identity.id
	m, ok := q.v.shards[id[0]][id]
	return ok && q.started > m.first && q.now < m.until
}

func (e *Engine) Match(keyID int64, session string, started, now time.Time) bool {
	q, ok := e.Lookup(started, now)
	return ok && q.Match(keyID, Verify(keyID, session))
}

// One shallow root copy, one clone per changed shard, no metadata or raw IDs.
type viewEdit struct {
	view
	dirty [256]bool
}

func (e *viewEdit) set(id sessionID, m mark) {
	i := id[0]
	if !e.dirty[i] {
		e.shards[i] = maps.Clone(e.shards[i])
		e.dirty[i] = true
	}
	before := len(e.shards[i])
	if m.until == 0 {
		delete(e.shards[i], id)
		if len(e.shards[i]) == 0 {
			e.shards[i] = nil
		}
	} else {
		if e.shards[i] == nil {
			e.shards[i] = make(map[sessionID]mark)
		}
		e.shards[i][id] = m
	}
	e.marks += len(e.shards[i]) - before
}

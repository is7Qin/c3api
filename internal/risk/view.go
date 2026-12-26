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

// Enforcing allows the caller to skip decoding borrowed input before Match.
func (e *Engine) Enforcing() bool {
	return e != nil && e.view.Load().policy.Mode == "enforce"
}

func (e *Engine) Match(keyID int64, session string, started, now time.Time) bool {
	if e == nil || keyID <= 0 {
		return false
	}
	v := e.view.Load()
	if v.policy.Mode != "enforce" || !started.After(v.activated) || started.After(now) || !validSession(session) {
		return false
	}
	id := digest(keyID, session)
	m, ok := v.shards[id[0]][id]
	return ok && started.UnixMicro() > m.first && now.UnixMicro() < m.until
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
	if m.until == 0 {
		delete(e.shards[i], id)
		if len(e.shards[i]) == 0 {
			e.shards[i] = nil
		}
		return
	}
	if e.shards[i] == nil {
		e.shards[i] = make(map[sessionID]mark)
	}
	e.shards[i][id] = m
}

// SPDX-License-Identifier: AGPL-3.0-or-later
package continuation

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/is7qin/c3api/internal/domain"
)

const filePrefix = "c3api:files:v1:id:"

var (
	ErrFileNotFound = errors.New("continuation: file not found")
	ErrFileConflict = errors.New("continuation: file conflict")
	ErrFileLimit    = errors.New("continuation: file limit exceeded")
	errFileData     = errors.New("continuation: invalid file state")
	errFileRedis    = errors.New("continuation: file store unavailable")
)

// FileOwner requires the issuing key even for other keys of the same user.
type FileOwner struct{ UserID, GroupID, KeyID int64 }

func (o FileOwner) valid() bool { return o.UserID > 0 && o.GroupID > 0 && o.KeyID > 0 }

func (o FileOwner) index() string {
	return fmt.Sprintf("c3api:files:v1:owner:%d:%d:%d", o.UserID, o.GroupID, o.KeyID)
}

// FileRecord contains only the provider's user_data metadata (Unix seconds)
// and the exact issuing route. RedisAcked is set by the store, not the caller.
type FileRecord struct {
	ID, Filename                            string
	Bytes, CreatedAt, ExpiresAt, TemplateID int64
	Binding                                 Binding
}

// ValidFileName checks the original multipart label, not a path or a sanitized
// basename. Apply the same boundary to the provider's metadata on return.
func ValidFileName(name string) bool {
	return len(name) > 0 && len(name) <= 255 && utf8.ValidString(name) && strings.TrimSpace(name) == name &&
		name != "." && name != ".." && !strings.ContainsAny(name, `/\:"`) &&
		strings.IndexFunc(name, func(c rune) bool { return !unicode.IsPrint(c) }) < 0
}

func (r FileRecord) valid() bool {
	const lastUnixSecond = 253402300799 // 9999-12-31, also exact as a Lua number
	return domain.ValidManagedFileID(r.ID) && ValidFileName(r.Filename) && r.Bytes > 0 && r.TemplateID > 0 &&
		r.CreatedAt > 0 && r.ExpiresAt > r.CreatedAt && r.ExpiresAt <= lastUnixSecond &&
		r.Binding.validate() == nil
}

// Revoke compares exact bytes. Reject even signed partial/duplicate pins or
// noncanonical arrays that JSON decoding alone could normalize or discard.
func (r *FileRecord) decode(body string) bool {
	if json.Unmarshal([]byte(body), r) != nil || !r.valid() || !r.Binding.RedisAcked {
		return false
	}
	canonical, _ := json.Marshal(r)
	return string(canonical) == body
}

// The global ID key is independent of owner and secret rotation. Authenticate
// the canonical record against the owner index so neither copied membership
// nor a modified (even still well-formed) record grants access.
func (s *Store) fileTag(index, body string) []byte {
	return hmacTruncate128(s.hmacKey, []byte(index+body))
}

// One EVAL even on a cold connection. Never propagate Redis text or payloads.
func (s *Store) fileEval(ctx context.Context, script, index string, args ...any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	value, err := s.client.Eval(ctx, script, []string{index}, args...).Result()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, errFileRedis
	}
	return value, nil
}

// PublishFile claims an ID once across all owners; even an identical retry conflicts.
func (s *Store) PublishFile(ctx context.Context, owner FileOwner, rec FileRecord) error {
	return s.writeFile(ctx, owner, rec, publishFileLua)
}

// RevokeFile removes the exact record before a provider DELETE. Keep an empty
// ID fence until the original deadline, including after an ambiguous DELETE.
func (s *Store) RevokeFile(ctx context.Context, owner FileOwner, rec FileRecord) error {
	return s.writeFile(ctx, owner, rec, revokeFileLua)
}

func (s *Store) writeFile(ctx context.Context, owner FileOwner, rec FileRecord, script string) error {
	if !owner.valid() || !rec.valid() {
		return errFileData
	}
	index := owner.index()
	rec.Binding.RedisAcked = true
	body, _ := json.Marshal(rec)
	wire := append(s.fileTag(index, string(body)), body...)
	start := s.now()
	result, err := s.fileEval(ctx, script, index, rec.ID, wire, rec.CreatedAt, rec.ExpiresAt)
	if err != nil {
		return err
	}
	// A delayed ACK must not authorize a DELETE after the ID fence expired.
	if ttl, ok := result.(int64); ok && ttl > 0 && ttl <= TTL.Milliseconds() &&
		time.Duration(ttl)*time.Millisecond > s.now().Sub(start) {
		return nil
	}
	switch result {
	case "missing":
		return ErrFileNotFound
	case "conflict":
		return ErrFileConflict
	case "limit":
		return ErrFileLimit
	default:
		return errFileData
	}
}

// LookupFiles returns all requested records in input order or none.
func (s *Store) LookupFiles(ctx context.Context, owner FileOwner, ids []string) ([]FileRecord, error) {
	if !owner.valid() {
		return nil, errFileData
	}
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > 16 {
		return nil, ErrFileLimit
	}
	return s.readFiles(ctx, owner, ids)
}

// ListFiles returns the whole bounded local index. The HTTP layer owns ordering.
func (s *Store) ListFiles(ctx context.Context, owner FileOwner) ([]FileRecord, error) {
	if !owner.valid() {
		return nil, errFileData
	}
	return s.readFiles(ctx, owner, nil)
}

func (s *Store) readFiles(ctx context.Context, owner FileOwner, ids []string) ([]FileRecord, error) {
	args := make([]any, len(ids))
	for i, id := range ids {
		if !domain.ValidManagedFileID(id) {
			return nil, errFileData
		}
		args[i] = id
	}
	index := owner.index()
	start := s.now()
	result, err := s.fileEval(ctx, readFilesLua, index, args...)
	if err != nil {
		return nil, err
	}
	elapsed := s.now().Sub(start)
	rows, ok := result.([]any)
	if !ok || len(rows) > 100 {
		return nil, errFileData
	}
	if len(ids) > 0 && len(rows) != len(ids) {
		return nil, ErrFileNotFound
	}
	// Decode directly into the result to avoid a separate escaping record per row.
	records := make([]FileRecord, len(rows))
	n := 0
	for i, raw := range rows {
		row, ok := raw.([]any)
		if !ok || len(row) != 4 {
			return nil, errFileData
		}
		id, _ := row[0].(string)
		wire, _ := row[1].(string)
		expiry, _ := row[2].(int64)
		ttl, _ := row[3].(int64)
		rec := &records[n]
		if len(wire) <= 16 || !hmac.Equal([]byte(wire[:16]), s.fileTag(index, wire[16:])) ||
			!rec.decode(wire[16:]) ||
			rec.ID != id || (len(ids) > 0 && id != ids[i]) ||
			expiry <= rec.CreatedAt || expiry > rec.ExpiresAt || ttl <= 0 || ttl > TTL.Milliseconds() {
			return nil, errFileData
		}
		// As for response bindings, a command cannot add its RTT to the lease.
		if time.Duration(ttl)*time.Millisecond <= elapsed {
			if len(ids) > 0 {
				return nil, ErrFileNotFound
			}
			*rec = FileRecord{} // the next row may omit Egress
			continue
		}
		n++
	}
	return records[:n], nil
}

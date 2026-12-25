// SPDX-License-Identifier: AGPL-3.0-or-later
package continuation

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/redisx"
)

func fileFixture(t *testing.T) (*miniredis.Miniredis, *Store, FileOwner, FileRecord) {
	t.Helper()
	mr, s := newMiniredisStore(t, "synthetic-files")
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	mr.SetTime(now)
	return mr, s, FileOwner{9007199254740993, 9007199254740995, 9007199254740997}, FileRecord{
		ID: "file-test", Filename: "录音.wav", Bytes: 42, CreatedAt: now.Unix(), ExpiresAt: now.Unix() + 3600,
		TemplateID: 9007199254740999, Binding: Binding{AccountID: 9007199254741001, Fingerprint: fp(t), IdentityRevision: 9007199254741003},
	}
}

func TestFileEgressLegacyRevoke(t *testing.T) {
	mr, s, owner, rec := fileFixture(t)
	ctx := t.Context()
	// Independent pre-pin encoding: a changed Binding shape must not break bytewise revoke.
	fingerprint, err := json.Marshal(rec.Binding.Fingerprint)
	require.NoError(t, err)
	body := fmt.Sprintf(`{"ID":"file-test","Filename":"录音.wav","Bytes":42,"CreatedAt":%d,"ExpiresAt":%d,"TemplateID":9007199254740999,"Binding":{"AccountID":9007199254741001,"Fingerprint":%s,"IdentityRevision":9007199254741003,"RedisAcked":true}}`, rec.CreatedAt, rec.ExpiresAt, fingerprint)
	index := owner.index()
	wire := append(s.fileTag(index, body), body...)
	ttl, err := s.fileEval(ctx, publishFileLua, index, rec.ID, wire, rec.CreatedAt, rec.ExpiresAt)
	require.NoError(t, err)
	require.Equal(t, time.Hour.Milliseconds(), ttl)
	got, err := s.LookupFiles(ctx, owner, []string{rec.ID})
	require.NoError(t, err)
	rec.Binding.RedisAcked = true
	require.Equal(t, []FileRecord{rec}, got)
	require.NoError(t, s.RevokeFile(ctx, owner, got[0]))
	fence, err := mr.Get(filePrefix + rec.ID)
	require.NoError(t, err)
	require.Empty(t, fence)
}

func TestFileEgressPin(t *testing.T) {
	_, s, owner, rec := fileFixture(t)
	ctx := t.Context()
	key := domain.EgressResourceKey{1, 15: 2}
	for _, pin := range []domain.EgressPin{{ProxyID: 7}, {Key: key}, {ProxyID: -1, Key: key}} {
		rec.Binding.Egress = pin
		require.ErrorIs(t, s.PublishFile(ctx, owner, rec), errFileData)
		require.ErrorIs(t, s.RevokeFile(ctx, owner, rec), errFileData)
	}
	rec.Binding.Egress = domain.EgressPin{ProxyID: 9007199254740993, Key: key}
	require.NoError(t, s.PublishFile(ctx, owner, rec))
	got, err := s.LookupFiles(ctx, owner, []string{rec.ID})
	require.NoError(t, err)
	rec.Binding.RedisAcked = true
	require.Equal(t, []FileRecord{rec}, got)
	otherID, otherKey, legacy := rec, rec, rec
	otherID.Binding.Egress.ProxyID++
	otherKey.Binding.Egress.Key[0]++
	legacy.Binding.Egress = domain.EgressPin{}
	for _, stale := range []FileRecord{otherID, otherKey, legacy} {
		require.ErrorIs(t, s.RevokeFile(ctx, owner, stale), ErrFileConflict)
	}
	listed, err := s.ListFiles(ctx, owner)
	require.NoError(t, err)
	require.Equal(t, got, listed)
	require.NoError(t, s.RevokeFile(ctx, owner, listed[0]))
}

func TestFileEgressExpiredPinBeforeLegacy(t *testing.T) {
	_, s, owner, legacy := fileFixture(t)
	ctx := t.Context()
	short := legacy
	short.ID, short.ExpiresAt = "file-short", short.CreatedAt+1
	short.Binding.Egress = domain.EgressPin{ProxyID: 7, Key: domain.EgressResourceKey{1}}
	require.NoError(t, s.PublishFile(ctx, owner, short))
	require.NoError(t, s.PublishFile(ctx, owner, legacy))
	// A pin in a row expiring during the command must not survive into the next row.
	now := time.Unix(legacy.CreatedAt, 0)
	s.now = func() time.Time { now = now.Add(time.Second); return now }
	got, err := s.ListFiles(ctx, owner)
	require.NoError(t, err)
	legacy.Binding.RedisAcked = true
	require.Equal(t, []FileRecord{legacy}, got)
}

func TestFileEgressMalformedWire(t *testing.T) {
	mr, s, owner, rec := fileFixture(t)
	ctx := t.Context()
	require.NoError(t, s.PublishFile(ctx, owner, rec))
	key := filePrefix + rec.ID
	wire, err := mr.Get(key)
	require.NoError(t, err)
	for _, extra := range []string{
		`"Egress":null`, `"Egress":{}`, `"Egress":{"ProxyID":3}`, `"Egress":{"Key":[1]}`,
		`"Egress":{"ProxyID":3,"Key":[1]}`, `"Egress":{"ProxyID":3},"Egress":null`,
		`"Egress":{"ProxyID":3,"Key":[0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0]}`,
		`"Egress":{"ProxyID":0,"Key":[1,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0]}`,
		`"Egress":{"ProxyID":3,"ProxyID":3,"Key":[1,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0]}`,
		`"proxy_id":"3"`, `"egress_key":"ab0000000000000000000000000000cd"`, `"RedisAcked":true`,
	} {
		// Re-sign so the decoder, not the MAC, must reject a malformed or mixed shape.
		body := strings.TrimSuffix(wire[16:], `}}`) + `,` + extra + `}}`
		bad := append(s.fileTag(owner.index(), body), body...)
		require.NoError(t, s.client.Set(ctx, key, bad, time.Hour).Err())
		got, err := s.LookupFiles(ctx, owner, []string{rec.ID})
		require.ErrorIs(t, err, errFileData, "extension: %s", extra)
		require.Nil(t, got)
	}
}

func TestFileOwnerPrecisionAndRevoke(t *testing.T) {
	_, s, owner, rec := fileFixture(t)
	ctx := t.Context()
	require.NoError(t, s.PublishFile(ctx, owner, rec))
	other, err := New(s.client, "synthetic-files")
	require.NoError(t, err)
	rec.Binding.RedisAcked = true
	for _, foreign := range []FileOwner{
		{owner.UserID - 1, owner.GroupID, owner.KeyID},
		{owner.UserID, owner.GroupID + 1, owner.KeyID},
		{owner.UserID, owner.GroupID, owner.KeyID - 1},
	} {
		got, err := other.LookupFiles(ctx, foreign, []string{rec.ID})
		require.ErrorIs(t, err, ErrFileNotFound)
		require.Nil(t, got)
		got, err = other.ListFiles(ctx, foreign)
		require.NoError(t, err)
		require.Empty(t, got)
		require.ErrorIs(t, other.RevokeFile(ctx, foreign, rec), ErrFileNotFound)
		require.ErrorIs(t, other.PublishFile(ctx, foreign, rec), ErrFileConflict)
	}
	require.ErrorIs(t, other.PublishFile(ctx, owner, rec), ErrFileConflict)
	for _, change := range []func(*FileRecord){
		func(r *FileRecord) { r.Binding.IdentityRevision++ },
		func(r *FileRecord) { r.Binding.AccountID-- },
		func(r *FileRecord) { r.Binding.Fingerprint = fp2(t) },
		func(r *FileRecord) { r.TemplateID++ },
		func(r *FileRecord) { r.Filename = "changed.wav" },
		func(r *FileRecord) { r.ExpiresAt++ },
	} {
		stale := rec
		change(&stale)
		require.ErrorIs(t, other.RevokeFile(ctx, owner, stale), ErrFileConflict)
	}
	got, err := other.LookupFiles(ctx, owner, []string{rec.ID})
	require.NoError(t, err)
	require.Equal(t, []FileRecord{rec}, got)
	require.NoError(t, other.RevokeFile(ctx, owner, got[0]))
	require.ErrorIs(t, s.RevokeFile(ctx, owner, rec), ErrFileNotFound)
	_, err = s.LookupFiles(ctx, owner, []string{rec.ID})
	require.ErrorIs(t, err, ErrFileNotFound)
	got, err = s.ListFiles(ctx, owner)
	require.NoError(t, err)
	require.Empty(t, got)
	// A pending provider DELETE must not race another publication of this ID.
	owner.KeyID++
	require.ErrorIs(t, s.PublishFile(ctx, owner, rec), ErrFileConflict)
}

func TestFileLookupBatch(t *testing.T) {
	_, s, owner, rec := fileFixture(t)
	ctx := t.Context()
	var ids []string
	var want []FileRecord
	for i := 15; i >= 0; i-- {
		rec.ID = fmt.Sprintf("file-%02d", i)
		require.NoError(t, s.PublishFile(ctx, owner, rec))
		rec.Binding.RedisAcked = true
		ids = append(ids, rec.ID)
		want = append(want, rec)
	}
	h := &countHook{}
	s.client.AddHook(h)
	got, err := s.LookupFiles(ctx, owner, ids)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, int64(1), h.n.Load(), "even a cold batch takes one command")
	got, err = s.LookupFiles(ctx, owner, []string{ids[0], "file-missing", ids[1]})
	require.ErrorIs(t, err, ErrFileNotFound)
	require.Nil(t, got)
	h.n.Store(0)
	got, err = s.LookupFiles(ctx, owner, nil)
	require.NoError(t, err)
	require.Empty(t, got)
	_, err = s.LookupFiles(ctx, owner, append(ids, "file-extra"))
	require.ErrorIs(t, err, ErrFileLimit)
	_, err = s.LookupFiles(ctx, owner, []string{ids[0], "file/invalid"})
	require.Error(t, err)
	require.Zero(t, h.n.Load())
}

func TestFilePublishWriteFailure(t *testing.T) {
	for _, command := range []string{"EXPIREAT", "SET"} {
		t.Run(command, func(t *testing.T) {
			mr, s, owner, rec := fileFixture(t)
			ctx := t.Context()
			// Force just this subcommand to return an error without changing ACLs.
			broken := strings.Replace(publishFileLua, "'"+command+"'", "'FAIL_TEST_WRITE'", 1)
			require.ErrorIs(t, s.writeFile(ctx, owner, rec, broken), errFileRedis)
			require.Empty(t, mr.Keys(), "a failed publication cannot leave a permanent or dangling member")
			require.NoError(t, s.PublishFile(ctx, owner, rec))
			next := rec
			next.ID = "file-next"
			require.Error(t, s.writeFile(ctx, owner, next, broken))
			got, err := s.ListFiles(ctx, owner)
			require.NoError(t, err)
			require.Len(t, got, 1)
			require.Equal(t, rec.ID, got[0].ID)
			require.NoError(t, s.PublishFile(ctx, owner, next))
		})
	}
}

func TestFileConcurrentPublication(t *testing.T) {
	_, s, owner, rec := fileFixture(t)
	ctx := t.Context()
	start := make(chan struct{})
	results := make(chan error, 8)
	for i := range cap(results) {
		o := owner
		o.KeyID += int64(i)
		go func() {
			<-start
			results <- s.PublishFile(ctx, o, rec)
		}()
	}
	close(start)
	success := 0
	for range cap(results) {
		if err := <-results; err == nil {
			success++
		} else {
			require.ErrorIs(t, err, ErrFileConflict)
		}
	}
	require.Equal(t, 1, success)
	listed := 0
	for i := range cap(results) {
		o := owner
		o.KeyID += int64(i)
		got, err := s.ListFiles(ctx, o)
		require.NoError(t, err)
		listed += len(got)
	}
	require.Equal(t, 1, listed)
}

func TestFileOwnerCapAndExpiry(t *testing.T) {
	mr, s, owner, rec := fileFixture(t)
	ctx := t.Context()
	now := time.Unix(rec.CreatedAt, 0)
	for i := range 100 {
		r := rec
		r.ID = fmt.Sprintf("file-%03d", i)
		if i == 99 {
			r.ExpiresAt = r.CreatedAt + 1 // shorter last write must not shorten the index
		}
		require.NoError(t, s.PublishFile(ctx, owner, r))
	}
	require.ErrorIs(t, s.PublishFile(ctx, owner, rec), ErrFileLimit)
	all, err := s.ListFiles(ctx, owner)
	require.NoError(t, err)
	require.Len(t, all, 100)
	mr.FastForward(time.Second)
	mr.SetTime(now.Add(time.Second))
	_, err = s.LookupFiles(ctx, owner, []string{"file-099"})
	require.ErrorIs(t, err, ErrFileNotFound)
	all, err = s.ListFiles(ctx, owner)
	require.NoError(t, err)
	require.Len(t, all, 99)
	for _, r := range all {
		require.NotEqual(t, "file-099", r.ID)
	}
	require.NoError(t, s.PublishFile(ctx, owner, rec))
	// An evicted record must not consume the last slot until a UI list runs.
	require.True(t, mr.Del(filePrefix+"file-000"))
	start := make(chan struct{})
	results := make(chan error, 2)
	for i := range cap(results) {
		r := rec
		r.ID = fmt.Sprintf("file-replacement-%d", i)
		go func() {
			<-start
			results <- s.PublishFile(ctx, owner, r)
		}()
	}
	close(start)
	require.ElementsMatch(t, []error{nil, ErrFileLimit}, []error{<-results, <-results})
	mr.FastForward(3599 * time.Second)
	mr.SetTime(now.Add(time.Hour))
	all, err = s.ListFiles(ctx, owner)
	require.NoError(t, err)
	require.Empty(t, all)
	require.Empty(t, mr.Keys(), "neither file nor index can survive indefinitely")
}

func TestFileRevokeFenceExpires(t *testing.T) {
	mr, s, owner, rec := fileFixture(t)
	ctx := t.Context()
	require.NoError(t, s.PublishFile(ctx, owner, rec))
	mr.FastForward(time.Minute)
	mr.SetTime(time.Unix(rec.CreatedAt+60, 0))
	require.NoError(t, s.RevokeFile(ctx, owner, rec))
	v, err := mr.Get(filePrefix + rec.ID)
	require.NoError(t, err)
	require.Empty(t, v, "the fence retains no record")
	require.Equal(t, 59*time.Minute, mr.TTL(filePrefix+rec.ID))
	mr.FastForward(59 * time.Minute)
	mr.SetTime(time.Unix(rec.ExpiresAt, 0))
	require.Empty(t, mr.Keys())
	next := rec
	next.CreatedAt, next.ExpiresAt = rec.ExpiresAt, rec.ExpiresAt+3600
	require.NoError(t, s.PublishFile(ctx, owner, next))
	require.ErrorIs(t, s.RevokeFile(ctx, owner, rec), ErrFileConflict)
	got, err := s.LookupFiles(ctx, owner, []string{rec.ID})
	require.NoError(t, err)
	require.Equal(t, next.CreatedAt, got[0].CreatedAt)
}

func TestFileShortenedRecordExpiry(t *testing.T) {
	for _, op := range []string{"lookup", "list", "revoke"} {
		t.Run(op, func(t *testing.T) {
			mr, s, owner, rec := fileFixture(t)
			ctx := t.Context()
			require.NoError(t, s.PublishFile(ctx, owner, rec))
			key := filePrefix + rec.ID
			mr.SetTTL(key, time.Minute)
			switch op {
			case "lookup":
				got, err := s.LookupFiles(ctx, owner, []string{rec.ID})
				require.Error(t, err)
				require.Empty(t, got)
				require.Equal(t, time.Minute, mr.TTL(key), "reads must never renew")
			case "list":
				got, err := s.ListFiles(ctx, owner)
				require.Error(t, err)
				require.Empty(t, got)
				require.Equal(t, time.Minute, mr.TTL(key))
			case "revoke":
				err := s.RevokeFile(ctx, owner, rec)
				mr.FastForward(time.Minute)
				mr.SetTime(time.Unix(rec.CreatedAt+60, 0))
				owner.KeyID++
				require.ErrorIs(t, s.PublishFile(ctx, owner, rec), ErrFileConflict)
				require.Error(t, err, "malformed expiry must not authorize provider DELETE")
				v, err := mr.Get(key)
				require.NoError(t, err)
				require.Empty(t, v)
				require.Equal(t, 59*time.Minute, mr.TTL(key))
			}
		})
	}
}

func TestFileShortenedIndexScore(t *testing.T) {
	mr, s, owner, rec := fileFixture(t)
	ctx := t.Context()
	require.NoError(t, s.PublishFile(ctx, owner, rec))
	_, err := mr.ZAdd(owner.index(), float64(rec.CreatedAt+60), rec.ID)
	require.NoError(t, err)
	require.Error(t, s.RevokeFile(ctx, owner, rec))
	require.Equal(t, time.Hour, mr.TTL(filePrefix+rec.ID), "a corrupt score must never shorten the global claim")
	_, err = s.LookupFiles(ctx, owner, []string{rec.ID})
	require.Error(t, err)
}

func TestFileServerTimeAndHardExpiry(t *testing.T) {
	mr, s, owner, rec := fileFixture(t)
	ctx := t.Context()
	now := time.Unix(rec.CreatedAt, 0)
	mr.SetTime(now.Add(750 * time.Millisecond))
	rec.ExpiresAt = rec.CreatedAt + 2*86400
	require.NoError(t, s.PublishFile(ctx, owner, rec))
	mr.FastForward(time.Hour)
	mr.SetTime(now.Add(time.Hour + 750*time.Millisecond))
	_, err := s.LookupFiles(ctx, owner, []string{rec.ID})
	require.NoError(t, err)
	_, err = s.ListFiles(ctx, owner)
	require.NoError(t, err)
	require.ErrorIs(t, s.PublishFile(ctx, owner, rec), ErrFileConflict)
	for _, key := range mr.Keys() {
		require.Equal(t, 23*time.Hour-750*time.Millisecond, mr.TTL(key))
	}
	mr.FastForward(23*time.Hour - 750*time.Millisecond)
	mr.SetTime(now.Add(24 * time.Hour))
	require.Empty(t, mr.Keys())
	_, err = s.LookupFiles(ctx, owner, []string{rec.ID})
	require.ErrorIs(t, err, ErrFileNotFound)
	rec.ExpiresAt = rec.CreatedAt + 86400
	require.Error(t, s.PublishFile(ctx, owner, rec), "already expired by Redis TIME")
}

func TestFileExpiredDuringRoundTrip(t *testing.T) {
	_, s, owner, rec := fileFixture(t)
	ctx := t.Context()
	rec.ExpiresAt = rec.CreatedAt + 1
	require.NoError(t, s.PublishFile(ctx, owner, rec))
	cur := time.Unix(rec.CreatedAt, 0)
	s.now = func() time.Time {
		cur = cur.Add(time.Second) // one second between the send and return samples
		return cur
	}
	got, err := s.LookupFiles(ctx, owner, []string{rec.ID})
	require.ErrorIs(t, err, ErrFileNotFound)
	require.Nil(t, got)
	got, err = s.ListFiles(ctx, owner)
	require.NoError(t, err)
	require.Empty(t, got)
	require.Error(t, s.RevokeFile(ctx, owner, rec), "an expired fence cannot authorize a provider DELETE")
	rec.ID = "file-unacknowledged"
	require.Error(t, s.PublishFile(ctx, owner, rec), "an already-expired publication must not be acknowledged")
}

func TestValidFileName(t *testing.T) {
	for _, name := range []string{"x", "a b.txt", "声音.wav", strings.Repeat("文", 85)} {
		require.True(t, ValidFileName(name), "%q", name)
	}
	for _, name := range []string{
		"", " ", " a", "a ", ".", "..", "/absolute", "../path", `C:\a`, `C:a`, `\\server\x`,
		`a"b`, "a\r\nb", "a\x00", "a\t", "a\x7f", "a\u0085", "a\u2028", "a\u202e", "a\xff", strings.Repeat("文", 85) + "a",
	} {
		require.False(t, ValidFileName(name), "%q", name)
	}
}

func TestFileInvalidInput(t *testing.T) {
	mr, s, owner, rec := fileFixture(t)
	ctx := t.Context()
	for _, bad := range []FileOwner{{0, 2, 3}, {1, -1, 3}, {1, 2, 0}} {
		require.Error(t, s.PublishFile(ctx, bad, rec))
		_, err := s.ListFiles(ctx, bad)
		require.Error(t, err)
		_, err = s.LookupFiles(ctx, bad, []string{rec.ID})
		require.Error(t, err)
		require.Error(t, s.RevokeFile(ctx, bad, rec))
	}
	for _, change := range []func(*FileRecord){
		func(r *FileRecord) { r.ID = "file/unsafe" },
		func(r *FileRecord) { r.Bytes = 0 },
		func(r *FileRecord) { r.CreatedAt = 0 },
		func(r *FileRecord) { r.CreatedAt++ },
		func(r *FileRecord) { r.ExpiresAt = r.CreatedAt },
		func(r *FileRecord) { r.TemplateID = 0 },
		func(r *FileRecord) { r.Binding.AccountID = -1 },
		func(r *FileRecord) { r.Binding.IdentityRevision = 0 },
		func(r *FileRecord) { clear(r.Binding.Fingerprint[:]) },
	} {
		bad := rec
		change(&bad)
		err := s.PublishFile(ctx, owner, bad)
		require.Error(t, err)
		require.NotContains(t, err.Error(), bad.ID)
		require.NotContains(t, err.Error(), bad.Filename)
	}
	rec.Filename = "../bad.wav"
	require.Error(t, s.PublishFile(ctx, owner, rec))
	require.Empty(t, mr.Keys())
}

func TestFileMalformedState(t *testing.T) {
	for _, bad := range []string{"wrong type", "corrupt", "tampered", "no ttl", "oversize ttl", "lost record"} {
		t.Run(bad, func(t *testing.T) {
			mr, s, owner, rec := fileFixture(t)
			ctx := t.Context()
			require.NoError(t, s.PublishFile(ctx, owner, rec))
			key := filePrefix + rec.ID
			switch bad {
			case "wrong type":
				require.NoError(t, s.client.Set(ctx, owner.index(), "unexpected", time.Hour).Err())
			case "corrupt":
				require.NoError(t, s.client.Set(ctx, key, "private-corrupt-data", time.Hour).Err())
			case "tampered", "no ttl", "oversize ttl":
				value, err := mr.Get(key)
				require.NoError(t, err)
				var ttl time.Duration
				if bad == "tampered" {
					ttl = time.Hour
					value = strings.Replace(value, rec.Filename, "other.wav", 1)
				} else if bad == "oversize ttl" {
					ttl = 25 * time.Hour
				}
				require.NoError(t, s.client.Set(ctx, key, value, ttl).Err())
			case "lost record":
				require.True(t, mr.Del(key))
			}
			got, err := s.LookupFiles(ctx, owner, []string{rec.ID})
			require.Error(t, err)
			require.NotContains(t, err.Error(), "private")
			require.Nil(t, got)
			got, err = s.ListFiles(ctx, owner)
			require.Empty(t, got)
			if bad == "lost record" {
				require.NoError(t, err)
				require.False(t, mr.Exists(owner.index()))
			} else {
				require.Error(t, err)
				require.Error(t, s.PublishFile(ctx, owner, rec))
			}
			require.Error(t, s.RevokeFile(ctx, owner, rec))
		})
	}
}

func TestFileCopiedIndexCannotAuthorize(t *testing.T) {
	mr, s, owner, rec := fileFixture(t)
	ctx := t.Context()
	require.NoError(t, s.PublishFile(ctx, owner, rec))
	foreign := owner
	foreign.KeyID++
	_, err := mr.ZAdd(foreign.index(), float64(rec.ExpiresAt), rec.ID)
	require.NoError(t, err)
	mr.SetTTL(foreign.index(), time.Hour)
	got, err := s.LookupFiles(ctx, foreign, []string{rec.ID})
	require.Error(t, err)
	require.Empty(t, got)
	got, err = s.ListFiles(ctx, foreign)
	require.Error(t, err)
	require.Empty(t, got)
	require.Error(t, s.RevokeFile(ctx, foreign, rec))
	got, err = s.LookupFiles(ctx, owner, []string{rec.ID})
	require.NoError(t, err)
	require.Len(t, got, 1)
}

func TestFileOutageAndCancellation(t *testing.T) {
	mr, s, owner, rec := fileFixture(t)
	ctx := t.Context()
	require.NoError(t, s.PublishFile(ctx, owner, rec))
	h := &countHook{}
	s.client.AddHook(h)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, s.RevokeFile(canceled, owner, rec), context.Canceled)
	require.Zero(t, h.n.Load(), "already canceled writes never enter the client")
	mr.SetError("ERR private redis detail")
	got, err := s.LookupFiles(ctx, owner, []string{rec.ID})
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrFileNotFound)
	require.NotContains(t, err.Error(), "private")
	require.Nil(t, got)
	_, err = s.ListFiles(ctx, owner)
	require.Error(t, err)
	require.Error(t, s.PublishFile(ctx, owner, rec))
	require.Error(t, s.RevokeFile(ctx, owner, rec))
	mr.SetError("")
	_, err = s.LookupFiles(ctx, owner, []string{rec.ID})
	require.NoError(t, err)
}

func TestFilesRedis8(t *testing.T) {
	addr := os.Getenv("TEST_FILES_REDIS_ADDR")
	if addr == "" {
		t.Skip("set TEST_FILES_REDIS_ADDR to a disposable loopback Redis 8")
	}
	host, _, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", host)
	c, err := redisx.Open(redisx.Options{Addr: addr})
	require.NoError(t, err)
	defer redisx.Close(c)
	s, err := New(c, "synthetic-files")
	require.NoError(t, err)
	ctx := t.Context()
	now := time.Now()
	owner := FileOwner{now.UnixNano(), 2, 3}
	rec := FileRecord{ID: "file-" + rand.Text(), Filename: "test.bin", Bytes: 4, CreatedAt: now.Unix() - 1,
		ExpiresAt: now.Unix() + 3600, TemplateID: 5, Binding: Binding{AccountID: 9007199254740993, Fingerprint: fp(t), IdentityRevision: 7, RedisAcked: true}}
	require.NoError(t, s.PublishFile(ctx, owner, rec))
	defer func() { require.NoError(t, c.Del(ctx, owner.index(), filePrefix+rec.ID).Err()) }()
	foreign := owner
	foreign.KeyID++
	require.ErrorIs(t, s.PublishFile(ctx, foreign, rec), ErrFileConflict)
	got, err := s.LookupFiles(ctx, owner, []string{rec.ID})
	require.NoError(t, err)
	require.Equal(t, []FileRecord{rec}, got)
	got, err = s.ListFiles(ctx, owner)
	require.NoError(t, err)
	require.Equal(t, []FileRecord{rec}, got)
	for _, key := range []string{owner.index(), filePrefix + rec.ID} {
		ttl, err := c.PTTL(ctx, key).Result()
		require.NoError(t, err)
		require.Positive(t, ttl)
		require.LessOrEqual(t, ttl, time.Hour)
	}
	stale := rec
	stale.Binding.AccountID--
	require.ErrorIs(t, s.RevokeFile(ctx, owner, stale), ErrFileConflict)
	require.NoError(t, s.RevokeFile(ctx, owner, rec))
	_, err = s.LookupFiles(ctx, owner, []string{rec.ID})
	require.ErrorIs(t, err, ErrFileNotFound)
	require.ErrorIs(t, s.PublishFile(ctx, foreign, rec), ErrFileConflict)
	ttl, err := c.PTTL(ctx, filePrefix+rec.ID).Result()
	require.NoError(t, err)
	require.Positive(t, ttl)
	require.LessOrEqual(t, ttl, time.Hour)

	short := rec
	short.ID += "-short"
	require.NoError(t, s.PublishFile(ctx, owner, short))
	defer func() { require.NoError(t, c.Del(ctx, filePrefix+short.ID).Err()) }()
	require.NoError(t, c.PExpire(ctx, filePrefix+short.ID, time.Minute).Err())
	_, err = s.LookupFiles(ctx, owner, []string{short.ID})
	require.Error(t, err)
	require.Error(t, s.RevokeFile(ctx, owner, short))
	ttl, err = c.PTTL(ctx, filePrefix+short.ID).Result()
	require.NoError(t, err)
	require.Greater(t, ttl, time.Minute)
	require.LessOrEqual(t, ttl, time.Hour)
}

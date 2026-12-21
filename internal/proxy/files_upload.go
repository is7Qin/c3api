// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/is7qin/c3api/internal/continuation"
	"github.com/is7qin/c3api/internal/domain"
)

type fileUpload struct {
	file          *os.File
	name          string
	size, seconds int64
}

func (u *fileUpload) read(w http.ResponseWriter, r *http.Request, limit int64) *formatError {
	if r.ContentLength > limit {
		return errBody
	}
	ct := r.Header.Get("Content-Type")
	kind, params, err := mime.ParseMediaType(ct)
	boundary := params["boundary"]
	if err != nil || kind != "multipart/form-data" || len(r.Header.Values("Content-Type")) != 1 || len(params) != 1 ||
		strings.Count(ct, ";") != 1 || multipart.NewWriter(io.Discard).SetBoundary(boundary) != nil {
		return errFileRequest
	}
	stop := context.AfterFunc(r.Context(), func() { _ = r.Body.Close() })
	defer stop()
	body := http.MaxBytesReader(w, r.Body, limit)
	reader := multipart.NewReader(body, boundary)
	fields := make(map[string]string, 3)
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fileReadError(err)
		}
		// Part.FileName strips paths. Validate the original disposition instead,
		// including duplicate parameters and extended/escaped filename aliases.
		raw := part.Header.Get("Content-Disposition")
		kind, params, err := mime.ParseMediaType(raw)
		name, filename := params["name"], params["filename"]
		if err != nil || kind != "form-data" || len(part.Header.Values("Content-Disposition")) != 1 ||
			len(part.Header.Values("Content-Type")) > 1 || len(part.Header) != 1+len(part.Header.Values("Content-Type")) ||
			strings.Contains(raw, `\`) || strings.Count(raw, "*") != strings.Count(filename, "*") ||
			strings.Count(raw, ";") != len(params)+strings.Count(filename, ";") {
			return errFileRequest
		}
		switch name {
		case "file":
			// Some multipart writers percent-encode control bytes. Avoid a
			// second interpretation of an otherwise printable wire label.
			if len(params) != 2 || u.name != "" || !continuation.ValidFileName(filename) || strings.Contains(filename, "%") {
				return errFileRequest
			}
			u.name = filename
			u.size, err = io.Copy(u.file, part)
			if err != nil {
				return fileReadError(err)
			}
			if u.size == 0 {
				return errFileRequest
			}
		case "purpose", "expires_after[anchor]", "expires_after[seconds]":
			if len(params) != 1 || fields[name] != "" {
				return errFileRequest
			}
			b, err := io.ReadAll(io.LimitReader(part, 16))
			if err != nil {
				return fileReadError(err)
			}
			if len(b) == 0 || len(b) == 16 {
				return errFileRequest
			}
			fields[name] = string(b)
		default:
			return errFileRequest
		}
	}
	// A closing boundary does not imply HTTP EOF (chunked epilogue, read-ahead).
	if _, err := io.Copy(io.Discard, body); err != nil {
		return fileReadError(err)
	}
	if u.name == "" || fields["purpose"] != "user_data" {
		return errFileRequest
	}
	u.seconds = 86400
	if len(fields) > 1 {
		seconds, err := strconv.ParseUint(fields["expires_after[seconds]"], 10, 32)
		if fields["expires_after[anchor]"] != "created_at" || err != nil || seconds < 3600 || seconds > 86400 {
			return errFileRequest
		}
		u.seconds = int64(seconds)
	}
	if _, err := u.file.Seek(0, io.SeekStart); err != nil {
		return errFileUnavailable
	}
	return nil
}

func fileReadError(err error) *formatError {
	var tooLarge *http.MaxBytesError
	var disk *os.PathError
	switch {
	case errors.As(err, &tooLarge):
		return errBody
	case errors.As(err, &disk):
		return errFileUnavailable
	default:
		return errFileRequest
	}
}

func (u *fileUpload) confirm(resp *http.Response, key string) (continuation.FileRecord, bool) {
	var rec continuation.FileRecord
	var object, purpose string
	ok := readFileFields(resp, map[string]any{
		"object": &object, "purpose": &purpose, "id": &rec.ID, "filename": &rec.Filename,
		"bytes": &rec.Bytes, "created_at": &rec.CreatedAt, "expires_at": &rec.ExpiresAt,
	})
	// PublishFile also verifies the interval against Redis TIME. No later
	// gateway cutoff can be advertised: the requested lifetime is at most 24h.
	return rec, ok && object == "file" && purpose == "user_data" && domain.ValidManagedFileID(rec.ID) &&
		continuation.ValidFileName(rec.Filename) && rec.Filename == u.name && rec.Bytes == u.size &&
		!strings.Contains(rec.ID, key) && !strings.Contains(rec.Filename, key) &&
		rec.CreatedAt > 0 && rec.ExpiresAt > rec.CreatedAt && rec.ExpiresAt-rec.CreatedAt == u.seconds
}

// SPDX-License-Identifier: AGPL-3.0-or-later
package aiclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

var errFileRequest = errors.New("aiclient: invalid file request")

// FilesCreate streams the validated spool between fresh multipart headers and
// footer. No pipe goroutine, replayable body, or client-selected boundary.
func (f *Factory) FilesCreate(ctx context.Context, base, key, filename string, seconds int64, file io.Reader, size int64, hc *http.Client) (*http.Response, error) {
	if file == nil || size <= 0 || strings.ContainsAny(filename, "\r\n") {
		return nil, errFileRequest
	}
	var envelope bytes.Buffer
	mw := multipart.NewWriter(&envelope)
	// All writes here are to a bytes.Buffer, not the network or the spool.
	_ = mw.WriteField("purpose", "user_data")
	_ = mw.WriteField("expires_after[anchor]", "created_at")
	_ = mw.WriteField("expires_after[seconds]", strconv.FormatInt(seconds, 10))
	if _, err := mw.CreateFormFile("file", filename); err != nil {
		return nil, errFileRequest
	}
	split := envelope.Len()
	_ = mw.Close()
	b := envelope.Bytes()
	body := io.MultiReader(bytes.NewReader(b[:split]), io.LimitReader(file, size), bytes.NewReader(b[split:]))
	return fileRequest(ctx, hc, base, key, http.MethodPost, "", mw.FormDataContentType(), body, size+int64(len(b)))
}

func (f *Factory) FilesContent(ctx context.Context, base, key, id string, hc *http.Client) (*http.Response, error) {
	return fileRequest(ctx, hc, base, key, http.MethodGet, id, "", nil, 0)
}

func (f *Factory) FilesDelete(ctx context.Context, base, key, id string, hc *http.Client) (*http.Response, error) {
	return fileRequest(ctx, hc, base, key, http.MethodDelete, id, "", nil, 0)
}

// The leased base is a trusted bare origin. This resource never takes inbound
// headers, request_patch, or arbitrary paths. Don't cache owner-specific URLs.
func fileRequest(ctx context.Context, hc *http.Client, base, key, method, id, contentType string, body io.Reader, size int64) (*http.Response, error) {
	if hc == nil {
		return nil, errNilEgressClient
	}
	path := "/v1/files"
	if method != http.MethodPost {
		if id == "" || id == "." || id == ".." || url.PathEscape(id) != id {
			return nil, errFileRequest
		}
		path += "/" + id
		if method == http.MethodGet {
			path += "/content"
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(base, "/")+path, body)
	if err != nil || key == "" || req.URL.User != nil || req.URL.Path != path || req.URL.RawPath != "" {
		return nil, errFileRequest
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept-Encoding", "identity")
	if body != nil {
		req.Header.Set("Content-Type", contentType)
		req.ContentLength = size
	}
	client := *hc
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client.Do(req)
}

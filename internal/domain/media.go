// SPDX-License-Identifier: AGPL-3.0-or-later
package domain

import (
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/is7qin/c3api/internal/credential"
)

// SupportsManagedFiles checks the template at snapshot construction. The account
// must also inherit its URL, even if an override would have the same value.
func (t *Template) SupportsManagedFiles() bool {
	if !credential.SupportsManagedFiles(t.CredentialType) || t.Upstream != nil {
		return false
	}
	formats := t.SupportedFormats
	if !slices.Contains(formats, FormatOpenAIResponses) ||
		len(formats) != 1 && (len(formats) != 2 || !slices.Contains(formats, FormatOpenAIResponsesWS)) {
		return false
	}
	u, err := url.Parse(t.BaseURL)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(t.BaseURL, "?#") ||
		u.Path != "" && u.Path != "/" || u.RawPath != "" || strings.HasSuffix(u.Host, ":") {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()
}

// ValidManagedFileID is the shared wire and path boundary for managed files.
func ValidManagedFileID(id string) bool {
	if len(id) < 5 || len(id) > 64 || !strings.HasPrefix(id, "file") {
		return false
	}
	for _, c := range id[4:] {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// SPDX-License-Identifier: AGPL-3.0-or-later
package domain

import "strings"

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

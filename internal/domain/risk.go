// SPDX-License-Identifier: AGPL-3.0-or-later

package domain

import (
	"errors"
	"time"
)

// Only the dedicated management API handles this policy. It is not a DefaultSetting.
type RiskPolicy struct {
	Mode     string `json:"mode"`
	TTLHours int    `json:"ttl_hours"`
	Capacity int    `json:"capacity"`
}

// RiskRecord includes a client-supplied session. Only for the dedicated admin response.
type RiskRecord struct {
	ID                                 string
	UserID, KeyID, GroupID, AccountID  int64
	Session, Source, Model, Type, Mode string
	Count                              int
	FirstAt, LastAt, ExpiresAt         time.Time
}

// RiskFilter ranges are inclusive. Zero ids/counts/times and nil remaining
// bounds are unset. Session is exact; Model is a substring.
type RiskFilter struct {
	UserID, KeyID, GroupID, AccountID                            int64
	Session, Source, Model, Type, Mode                           string
	MinCount, MaxCount                                           int
	FirstFrom, FirstTo, LastFrom, LastTo, ExpiresFrom, ExpiresTo time.Time
	MinRemainingSeconds, MaxRemainingSeconds                     *int64
	Limit                                                        int
	Cursor                                                       string
}

type RiskPage struct {
	Rows            []RiskRecord
	Total, Capacity int
	Warning         bool
	NextCursor      string
	Now             time.Time
}

var (
	ErrRiskInvalid     = errors.New("invalid risk control input")
	ErrRiskConflict    = errors.New("risk session changed; refresh and retry")
	ErrRiskUnavailable = errors.New("risk control unavailable")
)

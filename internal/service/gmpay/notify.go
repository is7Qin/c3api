// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package gmpay

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/is7qin/c3api/internal/domain"
)

var errNotify = errors.New("gmpay: invalid notification")

type amountError struct{}

func (amountError) Error() string      { return "gmpay: invalid payment amount" }
func (amountError) FailReason() string { return domain.OrderFailReasonAmount }

func (*Provider) VerifyNotifyJSON(cfg domain.AccountConfig, body []byte) (domain.NotifyEvent, error) {
	c, err := configOf(cfg)
	if err != nil {
		return domain.NotifyEvent{}, err
	}
	// json/v2 rejects duplicate names and trailing data; retain the original numbers for accounting.
	var raw map[string]jsontext.Value
	if !domain.ShallowJSON(body, 1) || json.Unmarshal(body, &raw) != nil || len(raw) > 32 {
		return domain.NotifyEvent{}, errNotify
	}
	fields := notifyFields(raw)
	status, err := strconv.ParseInt(string(raw["status"]), 10, 64)
	if err != nil || raw["pid"].Kind() != '"' || raw["order_id"].Kind() != '"' || raw["trade_id"].Kind() != '"' ||
		raw["signature"].Kind() != '"' || fields.Get("amount") == "" ||
		fields.Get("currency") != "" && raw["currency"].Kind() != '"' ||
		!domain.ValidOutTradeNo(fields.Get("order_id")) || !identifier.MatchString(fields.Get("trade_id")) ||
		!c.verified(fields) || fields.Get("pid") != c.pid {
		return domain.NotifyEvent{}, errNotify
	}

	ev := domain.NotifyEvent{OutTradeNo: fields.Get("order_id"), TradeNo: fields.Get("trade_id")}
	minor, err := domain.ParsePayMinor(string(raw["amount"]))
	if err != nil || minor <= 0 {
		// Only a verified merchant and order can trigger the handler's amount audit.
		return ev, amountError{}
	}
	ev.PaidMinor, ev.PaidCurrency = minor, fields.Get("currency")
	ev.Status = domain.NotifyStatusOther
	if status == 2 {
		ev.Status = domain.NotifyStatusPaid
	}
	ev.Raw = map[string]string{"amount": string(raw["amount"])}
	for _, key := range []string{"pid", "order_id", "trade_id", "currency", "status", "token", "network"} {
		if v := fields.Get(key); v != "" {
			ev.Raw[key] = v
		}
	}
	return ev, nil
}

// Mirror the upstream float formatting for the MAC only. Extensions participate even if not audited.
func notifyFields(raw map[string]jsontext.Value) url.Values {
	fields := make(url.Values, len(raw))
	for key, val := range raw {
		if key == "" || ambiguous(key) {
			return nil
		}
		var s string
		switch val.Kind() {
		case 'n':
			continue
		case '"':
			if json.Unmarshal(val, &s) != nil || ambiguous(s) {
				return nil
			}
		case '0':
			f, err := strconv.ParseFloat(string(val), 64)
			if err != nil {
				return nil
			}
			s = strconv.FormatFloat(f, 'f', -1, 64)
		default:
			return nil
		}
		fields.Set(key, s)
	}
	return fields
}

func ambiguous(s string) bool {
	return strings.ContainsAny(s, "&=") || strings.IndexFunc(s, unicode.IsControl) >= 0
}

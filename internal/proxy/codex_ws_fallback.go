// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"sync"
	"time"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/logx"
)

// CaptureCodexWSFallback is the cached client's synchronous hook. Only the
// borrowed call context identifies the dispatch; the SDK owns all counting.
func CaptureCodexWSFallback(ctx context.Context, event sdkbridge.WSFallbackEvent) {
	if d := dispatchFromContext(ctx); d != nil {
		d.wsFallback = event
	}
}

type wsFallbackKey struct {
	templateID int64
	format     domain.RequestFormat
	reason     sdkbridge.WSFallbackReason
}

var wsFallbackGate sync.Map // wsFallbackKey → last claim (UnixNano), independent of 4xx sampling

type wsFallbackSample struct {
	event                 sdkbridge.WSFallbackEvent
	accountID, templateID int64
	cred                  credential.Type
	ordinal               uint8
}

func (d *dispatchScope) sampleWSFallback(dst []wsFallbackSample, format domain.RequestFormat, cred credential.Type) []wsFallbackSample {
	if d == nil || d.wsFallback.Reason == 0 || d.wsFallback.Phase == 0 {
		return dst
	}
	key := wsFallbackKey{d.attempt.TemplateID, format, d.wsFallback.Reason}
	if !claimWarn(&wsFallbackGate, key, time.Now().UnixNano(), int64(time.Minute)) {
		return dst
	}
	return append(dst, wsFallbackSample{
		event: d.wsFallback, accountID: d.attempt.AccountID, templateID: d.attempt.TemplateID,
		ordinal: d.attempt.Ordinal, cred: cred,
	})
}

func (p *Proxy) warnWSFallbacks(reqID string, format, routeFormat domain.RequestFormat, samples []wsFallbackSample) {
	if routeFormat == "" {
		routeFormat = format
	}
	for _, s := range samples {
		e := s.event
		fields := make([]logx.Field, 0, 12)
		fields = append(fields,
			logx.String("request_id", reqID),
			logx.Int("attempt_ordinal", int(s.ordinal)),
			logx.Int64("account_id", s.accountID),
			logx.Int64("template_id", s.templateID),
			logx.String("format", string(format)),
			logx.String("route_format", string(routeFormat)),
			logx.Any("credential_type", s.cred),
			logx.String("reason", e.Reason.String()),
			logx.String("phase", e.Phase.String()))
		if e.Phase != sdkbridge.WSFallbackHandshake {
			fields = append(fields,
				logx.Int64("frame_bytes", e.FrameBytes),
				logx.Int64("advertised_limit_bytes", e.AdvertisedLimitBytes),
				logx.Bool("ws_reused", e.Reused))
		}
		p.log.Warn("codex websocket fallback to http", fields...)
	}
}

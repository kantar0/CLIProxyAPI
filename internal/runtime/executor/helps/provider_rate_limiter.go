package helps

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"golang.org/x/time/rate"
)

// rateLimitWindowFallback is the pause applied after an upstream rate-limit
// rejection that carries no usable Retry-After hint. Providers that cap
// requests per minute count failures too, so anything shorter keeps the
// window permanently saturated with rejected retries.
const rateLimitWindowFallback = time.Minute

var (
	rateLimiterMu sync.Mutex
	rateLimiters  = make(map[string]*rate.Limiter)
	rateProfiles  = make(map[string]string)
	rateBlockedAt = make(map[string]time.Time)
)

// providerRateKey builds the limiter identity shared by the wait and the
// upstream-rejection paths. An empty result means rate limiting is not
// configured for this provider.
func providerRateKey(compat *config.OpenAICompatibility, providerKey, authID string) string {
	if compat == nil || compat.RequestsPerMinute <= 0 {
		return ""
	}
	key := strings.TrimSpace(compat.Name)
	if key == "" {
		key = strings.TrimSpace(providerKey)
	}
	if key == "" {
		return ""
	}
	if authID != "" {
		key = key + "|" + authID
	}
	return key
}

// WaitProviderRateLimit checks if rate limiting (requests per minute) is configured
// for this provider or auth credential, and blocks until a token is available or ctx is cancelled.
// It also honours any pause installed by a previous upstream rate-limit rejection.
func WaitProviderRateLimit(ctx context.Context, compat *config.OpenAICompatibility, providerKey, authID string) error {
	key := providerRateKey(compat, providerKey, authID)
	if key == "" {
		return nil
	}

	rpm := compat.RequestsPerMinute
	profile := strconv.Itoa(rpm)

	rateLimiterMu.Lock()
	limiter, exists := rateLimiters[key]
	if !exists || rateProfiles[key] != profile {
		// Convert RPM to rate.Limit (requests per second) with a burst capacity of 1
		// to strictly smooth out bursts and prevent 429 rate limit spikes upstream.
		limit := rate.Every(time.Minute / time.Duration(rpm))
		limiter = rate.NewLimiter(limit, 1)
		rateLimiters[key] = limiter
		rateProfiles[key] = profile
	}
	blockedUntil := rateBlockedAt[key]
	rateLimiterMu.Unlock()

	if pause := time.Until(blockedUntil); pause > 0 {
		timer := time.NewTimer(pause)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return limiter.Wait(ctx)
}

// NoteProviderRateLimited records an upstream rate-limit rejection so subsequent
// requests for the same provider pause until the upstream window is expected to
// reset. Without this, the limiter keeps feeding the upstream failed requests
// that extend the very window that rejected them.
func NoteProviderRateLimited(compat *config.OpenAICompatibility, providerKey, authID string, header http.Header) {
	key := providerRateKey(compat, providerKey, authID)
	if key == "" {
		return
	}
	pause := parseRetryAfter(header)
	if pause <= 0 {
		pause = rateLimitWindowFallback
	}
	until := time.Now().Add(pause)

	rateLimiterMu.Lock()
	if current, ok := rateBlockedAt[key]; !ok || until.After(current) {
		rateBlockedAt[key] = until
	}
	rateLimiterMu.Unlock()
}

// parseRetryAfter reads a Retry-After header in either delay-seconds or HTTP-date form.
func parseRetryAfter(header http.Header) time.Duration {
	if header == nil {
		return 0
	}
	raw := strings.TrimSpace(header.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(raw); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(raw); err == nil {
		if delay := time.Until(when); delay > 0 {
			return delay
		}
	}
	return 0
}

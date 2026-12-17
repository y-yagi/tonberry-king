package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// Plan usage: how much of the Claude plan's rate limits (the 5-hour session
// and the week) is used, as `/usage` in Claude Code shows it. It is read from
// the OAuth usage endpoint with the token Claude Code keeps in
// ~/.claude/.credentials.json. The endpoint is not documented, so any change
// to it only makes the usage unavailable.

const (
	planUsageURL = "https://api.anthropic.com/api/oauth/usage"
	// The endpoint is rate limited per account, and Claude Code itself reads
	// it with the same token, so it is read sparingly: the numbers move slowly
	// enough that a few minutes old is fine.
	planUsageTTL = 5 * time.Minute
	// After a failure the next try waits planUsageRetryMin, doubling with each
	// failure in a row up to planUsageRetryMax, so a failure right after start
	// is retried fairly soon. A rate limit (HTTP 429) waits at least
	// planUsageRateLimitMin. A Retry-After from the server is waited out in
	// full, up to planUsageRetryAfterMax.
	planUsageRetryMin      = 1 * time.Minute
	planUsageRetryMax      = 15 * time.Minute
	planUsageRateLimitMin  = 5 * time.Minute
	planUsageRetryAfterMax = time.Hour
)

type usageLimit struct {
	Percent  float64 `json:"percent"`
	ResetsAt string  `json:"resets_at,omitempty"`
	// Detail is a ready-made description, e.g. the amount spent.
	Detail string `json:"detail,omitempty"`
}

type planUsage struct {
	Session *usageLimit `json:"session,omitempty"`
	Weekly  *usageLimit `json:"weekly,omitempty"`
	// Monthly is the usage-credit spend limit, which plans such as enterprise
	// have instead of the session and weekly limits.
	Monthly *usageLimit `json:"monthly,omitempty"`
	// Per-model weekly limits, present only on plans that have them.
	WeeklyOpus   *usageLimit `json:"weekly_opus,omitempty"`
	WeeklySonnet *usageLimit `json:"weekly_sonnet,omitempty"`
	Warning      float64     `json:"warning,omitempty"`
	Critical     float64     `json:"critical,omitempty"`
	FetchedAt    time.Time   `json:"fetched_at"`
	Error        string      `json:"error,omitempty"`
	// RetryAt is when the next fetch is tried, set only with Error.
	RetryAt *time.Time `json:"retry_at,omitempty"`
}

// retryAfterError is a failed request whose response said how long to wait.
type retryAfterError struct {
	msg         string
	after       time.Duration
	rateLimited bool
}

func (e *retryAfterError) Error() string { return e.msg }

type planUsageFetcher struct {
	url       string
	credsPath string
	client    *http.Client

	mu       sync.Mutex
	cached   *planUsage
	expires  time.Time
	failures int // failed fetches in a row
}

func newPlanUsageFetcher() *planUsageFetcher {
	return &planUsageFetcher{url: planUsageURL, credsPath: claudeCredentialsPath(), client: &http.Client{Timeout: 10 * time.Second}}
}

func claudeCredentialsPath() string {
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".claude")
	}
	return filepath.Join(dir, ".credentials.json")
}

// get returns the cached usage, fetching it again once the cache expires.
// The lock is held while fetching so concurrent callers make one request.
func (f *planUsageFetcher) get(ctx context.Context, now time.Time) planUsage {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cached != nil && now.Before(f.expires) {
		return *f.cached
	}
	u, err := f.fetch(ctx)
	u.FetchedAt = now
	ttl := planUsageTTL
	if err != nil {
		f.failures++
		ttl = retryDelay(err, f.failures)
		retryAt := now.Add(ttl)
		u = planUsage{FetchedAt: now, Error: err.Error(), RetryAt: &retryAt}
		if f.cached != nil && (f.cached.Session != nil || f.cached.Weekly != nil || f.cached.Monthly != nil) {
			// Keep showing the last good numbers, with the error alongside,
			// however many failures follow them.
			u = *f.cached
			u.Error = err.Error()
			u.RetryAt = &retryAt
		}
	} else {
		f.failures = 0
	}
	f.cached = &u
	f.expires = now.Add(ttl)
	return u
}

// retryDelay is how long to wait after the failures-th failure in a row.
func retryDelay(err error, failures int) time.Duration {
	d := planUsageRetryMin
	for i := 1; i < failures && d < planUsageRetryMax; i++ {
		d *= 2
	}
	d = min(d, planUsageRetryMax)
	var ra *retryAfterError
	if errors.As(err, &ra) {
		if ra.rateLimited {
			d = max(d, planUsageRateLimitMin)
		}
		if ra.after > d {
			d = min(ra.after, planUsageRetryAfterMax)
		}
	}
	return d
}

// parseRetryAfter reads a Retry-After header: seconds or an HTTP date.
func parseRetryAfter(v string, now time.Time) time.Duration {
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil {
		if n < 0 {
			return 0
		}
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

func (f *planUsageFetcher) accessToken() (string, error) {
	b, err := os.ReadFile(f.credsPath)
	if err != nil {
		return "", errors.New("no Claude credentials file")
	}
	var c struct {
		OAuth struct {
			AccessToken string `json:"accessToken"`
			ExpiresAt   int64  `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(b, &c); err != nil || c.OAuth.AccessToken == "" {
		return "", errors.New("no Claude OAuth token")
	}
	// Claude Code refreshes the token itself; we never do.
	if c.OAuth.ExpiresAt > 0 && time.Now().UnixMilli() >= c.OAuth.ExpiresAt {
		return "", errors.New("Claude OAuth token expired (start Claude Code to refresh it)")
	}
	return c.OAuth.AccessToken, nil
}

func (f *planUsageFetcher) fetch(ctx context.Context) (planUsage, error) {
	tok, err := f.accessToken()
	if err != nil {
		return planUsage{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.url, nil)
	if err != nil {
		return planUsage{}, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	res, err := f.client.Do(req)
	if err != nil {
		return planUsage{}, errors.New("usage request failed")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		msg := fmt.Sprintf("usage request: HTTP %d", res.StatusCode)
		if res.StatusCode == http.StatusTooManyRequests {
			msg = "usage request: rate limited (HTTP 429)"
		}
		return planUsage{}, &retryAfterError{
			msg:         msg,
			after:       parseRetryAfter(res.Header.Get("Retry-After"), time.Now()),
			rateLimited: res.StatusCode == http.StatusTooManyRequests,
		}
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return planUsage{}, errors.New("usage request failed")
	}
	return parsePlanUsage(body)
}

type rawLimit struct {
	Utilization        *float64 `json:"utilization"`
	UtilizationPrecise *float64 `json:"utilization_precise"`
	ResetsAt           string   `json:"resets_at"`
}

func (r *rawLimit) limit() *usageLimit {
	if r == nil {
		return nil
	}
	p := r.UtilizationPrecise
	if p == nil {
		p = r.Utilization
	}
	if p == nil {
		return nil
	}
	return &usageLimit{Percent: *p, ResetsAt: r.ResetsAt}
}

func parsePlanUsage(body []byte) (planUsage, error) {
	var raw struct {
		FiveHour     *rawLimit `json:"five_hour"`
		SevenDay     *rawLimit `json:"seven_day"`
		SevenDayOpus *rawLimit `json:"seven_day_opus"`
		SevenDaySonn *rawLimit `json:"seven_day_sonnet"`
		ExtraUsage   *struct {
			Enabled      bool     `json:"is_enabled"`
			MonthlyLimit *float64 `json:"monthly_limit"`
			UsedCredits  *float64 `json:"used_credits"`
			Utilization  *float64 `json:"utilization"`
			Currency     string   `json:"currency"`
			Decimals     *int     `json:"decimal_places"`
		} `json:"extra_usage"`
		Meter *struct {
			Warning  float64 `json:"warning"`
			Critical float64 `json:"critical"`
		} `json:"meter"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return planUsage{}, errors.New("unexpected usage response")
	}
	u := planUsage{
		Session:      raw.FiveHour.limit(),
		Weekly:       raw.SevenDay.limit(),
		WeeklyOpus:   raw.SevenDayOpus.limit(),
		WeeklySonnet: raw.SevenDaySonn.limit(),
		Warning:      75,
		Critical:     90,
	}
	if raw.Meter != nil && raw.Meter.Warning > 0 && raw.Meter.Critical > 0 {
		u.Warning, u.Critical = raw.Meter.Warning, raw.Meter.Critical
	}
	if e := raw.ExtraUsage; e != nil && e.Enabled && e.Utilization != nil {
		dec := 2
		if e.Decimals != nil {
			dec = *e.Decimals
		}
		div := math.Pow10(dec)
		detail := "Monthly usage credits"
		if e.UsedCredits != nil && e.MonthlyLimit != nil {
			detail = fmt.Sprintf("Monthly usage credits: %.*f / %.*f %s", dec, *e.UsedCredits/div, dec, *e.MonthlyLimit/div, e.Currency)
		}
		u.Monthly = &usageLimit{Percent: *e.Utilization, Detail: detail}
	}
	if u.Session == nil && u.Weekly == nil && u.Monthly == nil {
		return planUsage{}, errors.New("no usage limits in response")
	}
	return u, nil
}

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

const sampleUsage = `{"five_hour":{"utilization":8.0,"utilization_precise":7.2,"resets_at":"2026-12-14T01:09:59Z"},
"seven_day":{"utilization":19.0,"utilization_precise":18.6,"resets_at":"2026-12-19T20:59:59Z"},
"seven_day_opus":null,"seven_day_sonnet":null,"meter":{"show_from":70.0,"warning":75.0,"critical":90.0}}`

func TestParsePlanUsage(t *testing.T) {
	u, err := parsePlanUsage([]byte(sampleUsage))
	if err != nil {
		t.Fatal(err)
	}
	if u.Session == nil || u.Session.Percent != 7.2 || u.Session.ResetsAt != "2026-12-14T01:09:59Z" {
		t.Errorf("session = %+v", u.Session)
	}
	if u.Weekly == nil || u.Weekly.Percent != 18.6 {
		t.Errorf("weekly = %+v", u.Weekly)
	}
	if u.WeeklyOpus != nil || u.WeeklySonnet != nil {
		t.Errorf("per-model limits should be absent")
	}
	if u.Warning != 75 || u.Critical != 90 {
		t.Errorf("meter = %v/%v", u.Warning, u.Critical)
	}

	if _, err := parsePlanUsage([]byte(`{"five_hour":null,"seven_day":null}`)); err == nil {
		t.Error("expected an error with no limits")
	}
}

func writeCreds(t *testing.T, expiresAt int64) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), ".credentials.json")
	body := `{"claudeAiOauth":{"accessToken":"tok123","expiresAt":` + strconv.FormatInt(expiresAt, 10) + `}}`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPlanUsageFetcherCaches(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "Bearer tok123" || r.Header.Get("anthropic-beta") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(sampleUsage))
	}))
	defer srv.Close()

	f := &planUsageFetcher{url: srv.URL, credsPath: writeCreds(t, time.Now().Add(time.Hour).UnixMilli()), client: srv.Client()}
	now := time.Now()
	u := f.get(context.Background(), now)
	if u.Error != "" || u.Session == nil {
		t.Fatalf("usage = %+v", u)
	}
	f.get(context.Background(), now.Add(30*time.Second))
	if calls != 1 {
		t.Errorf("calls = %d, want 1 (cached)", calls)
	}
	f.get(context.Background(), now.Add(planUsageTTL))
	if calls != 2 {
		t.Errorf("calls = %d, want 2 after expiry", calls)
	}
}

func TestPlanUsageFetcherKeepsLastGoodOnError(t *testing.T) {
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Write([]byte(sampleUsage))
	}))
	defer srv.Close()

	f := &planUsageFetcher{url: srv.URL, credsPath: writeCreds(t, 0), client: srv.Client()}
	now := time.Now()
	f.get(context.Background(), now)
	fail = true
	u := f.get(context.Background(), now.Add(planUsageTTL))
	if u.Error == "" || u.Session == nil || u.Session.Percent != 7.2 {
		t.Errorf("usage = %+v", u)
	}
}

func TestPlanUsageFetcherExpiredToken(t *testing.T) {
	f := &planUsageFetcher{url: "http://127.0.0.1:1", credsPath: writeCreds(t, time.Now().Add(-time.Minute).UnixMilli()), client: http.DefaultClient}
	u := f.get(context.Background(), time.Now())
	if u.Error == "" || u.Session != nil {
		t.Errorf("usage = %+v", u)
	}
}

func TestPlanUsageFetcherRetriesSoonAfterStartFailure(t *testing.T) {
	fail := true
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Write([]byte(sampleUsage))
	}))
	defer srv.Close()

	f := &planUsageFetcher{url: srv.URL, credsPath: writeCreds(t, 0), client: srv.Client()}
	now := time.Now()
	u := f.get(context.Background(), now)
	if u.Error == "" || u.RetryAt == nil || !u.RetryAt.Equal(now.Add(planUsageRetryMin)) {
		t.Fatalf("usage = %+v", u)
	}
	f.get(context.Background(), now.Add(planUsageRetryMin-time.Second))
	if calls != 1 {
		t.Errorf("calls = %d, want 1 before the retry", calls)
	}
	// The second failure in a row waits twice as long.
	u = f.get(context.Background(), now.Add(planUsageRetryMin))
	if calls != 2 || u.RetryAt == nil || !u.RetryAt.Equal(now.Add(3*planUsageRetryMin)) {
		t.Errorf("calls = %d, usage = %+v", calls, u)
	}
	fail = false
	u = f.get(context.Background(), now.Add(3*planUsageRetryMin))
	if u.Error != "" || u.RetryAt != nil || u.Session == nil || f.failures != 0 {
		t.Errorf("usage = %+v, failures = %d", u, f.failures)
	}
}

func TestPlanUsageFetcherHonorsRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	f := &planUsageFetcher{url: srv.URL, credsPath: writeCreds(t, 0), client: srv.Client()}
	now := time.Now()
	u := f.get(context.Background(), now)
	if u.Error == "" || u.RetryAt == nil || !u.RetryAt.Equal(now.Add(10*time.Minute)) {
		t.Errorf("usage = %+v", u)
	}
}

func TestPlanUsageFetcherKeepsLastGoodOverFailures(t *testing.T) {
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Write([]byte(sampleUsage))
	}))
	defer srv.Close()

	f := &planUsageFetcher{url: srv.URL, credsPath: writeCreds(t, 0), client: srv.Client()}
	now := time.Now()
	f.get(context.Background(), now)
	fail = true
	f.get(context.Background(), now.Add(planUsageTTL))
	u := f.get(context.Background(), now.Add(planUsageTTL+planUsageRateLimitMin))
	if u.Error == "" || u.Session == nil || u.Session.Percent != 7.2 {
		t.Errorf("usage = %+v", u)
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		v    string
		want time.Duration
	}{
		{"", 0},
		{"120", 2 * time.Minute},
		{"-5", 0},
		{"soon", 0},
		{now.Add(90 * time.Second).Format(http.TimeFormat), 90 * time.Second},
		{now.Add(-time.Minute).Format(http.TimeFormat), 0},
	} {
		if got := parseRetryAfter(c.v, now); got != c.want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", c.v, got, c.want)
		}
	}
}

func TestParsePlanUsageExtraUsageOnly(t *testing.T) {
	body := []byte(`{"five_hour":null,"seven_day":null,"extra_usage":{"is_enabled":true,"monthly_limit":30000,"used_credits":20797.0,"utilization":69.3,"currency":"USD","decimal_places":2}}`)
	u, err := parsePlanUsage(body)
	if err != nil {
		t.Fatal(err)
	}
	if u.Monthly == nil || u.Monthly.Percent != 69.3 || u.Monthly.Detail != "Monthly usage credits: 207.97 / 300.00 USD" {
		t.Fatalf("unexpected monthly: %+v", u.Monthly)
	}
}

func TestRetryDelayRateLimited(t *testing.T) {
	rl := &retryAfterError{msg: "429", rateLimited: true}
	if got := retryDelay(rl, 1); got != planUsageRateLimitMin {
		t.Errorf("first 429 = %v, want %v", got, planUsageRateLimitMin)
	}
	if got := retryDelay(rl, 10); got != planUsageRetryMax {
		t.Errorf("many 429s = %v, want %v", got, planUsageRetryMax)
	}
	if got := retryDelay(errors.New("x"), 1); got != planUsageRetryMin {
		t.Errorf("other failure = %v, want %v", got, planUsageRetryMin)
	}
}

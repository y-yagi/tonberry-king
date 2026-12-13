package main

import (
	"context"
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
	f.get(context.Background(), now.Add(2*time.Minute))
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
	u := f.get(context.Background(), now.Add(2*time.Minute))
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

package web

import (
	"context"
	"encoding/xml"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/carbonarok/curio/internal/store"
)

var london, _ = time.LoadLocation("Europe/London")

func setup(t *testing.T, key string) (*Server, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "curio.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	runAt := time.Date(2026, 12, 3, 6, 41, 0, 0, time.UTC)
	id, _ := st.StartRun(ctx, "2026-12-03", "opus", runAt.Add(-10*time.Minute), time.Hour)
	err = st.FinishRun(ctx, id, "2026-12-03", []store.Pick{
		{Day: "2026-12-03", Rank: 1, Tag: "FUN", Title: "Jailbreaking a <Kindle>", Source: "Some Blog", URL: "https://blog.example/kindle", Key: "blog.example/kindle", Domain: "blog.example", Why: "Old Kindle & new tricks", Published: "2026-12-01"},
		{Day: "2026-12-03", Rank: 2, Tag: "WORK", Title: "EVPN in a homelab", Source: "Net Notes", URL: "https://net.example/evpn", Key: "net.example/evpn", Domain: "net.example", Why: "Your field, small scale"},
	}, store.Outcome{Model: "claude-opus-5-5", Turns: 38, Dropped: 2, CostUSD: 1.5}, runAt)
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{
		Store: st, BaseURL: "https://curio.example.com", AccessKey: key, Location: london,
		Log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:  func() time.Time { return time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC) },
		Next: func(time.Time) time.Time { return time.Date(2026, 12, 4, 6, 30, 0, 0, london) },
	}
	return srv, st
}

func get(h http.Handler, path string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAccessKey(t *testing.T) {
	srv, _ := setup(t, "s3cret")
	h := srv.Handler()

	if rec := get(h, "/healthz"); rec.Code != 200 {
		t.Fatalf("healthz without a key: %d", rec.Code)
	}
	for _, path := range []string{"/", "/feed.xml", "/day/2026-12-03", "/?key=wrong"} {
		if rec := get(h, path); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without the key: %d, want 401", path, rec.Code)
		}
	}

	// The page with ?key= remembers it in a cookie and drops it from the address.
	rec := get(h, "/day/2026-12-03?key=s3cret")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/day/2026-12-03" {
		t.Fatalf("visit with key: %d to %q", rec.Code, rec.Header().Get("Location"))
	}
	cookie := rec.Result().Cookies()[0]
	if !cookie.HttpOnly || !cookie.Secure || cookie.Value != "s3cret" {
		t.Fatalf("cookie = %+v", cookie)
	}
	if rec := get(h, "/", cookie); rec.Code != 200 {
		t.Fatalf("with the cookie: %d", rec.Code)
	}

	// Feed readers send the key in the address every time.
	if rec := get(h, "/feed.xml?key=s3cret"); rec.Code != 200 {
		t.Fatalf("feed with key: %d", rec.Code)
	}
	if got := get(h, "/healthz").Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("Referrer-Policy = %q", got)
	}
}

func TestPage(t *testing.T) {
	srv, _ := setup(t, "")
	rec := get(srv.Handler(), "/")
	body := rec.Body.String()
	for _, want := range []string{
		"Today, Thursday 3 December",
		`<span class="tag tag-fun">FUN</span>Some Blog · 1 Dec`,
		`<a href="https://blog.example/kindle" rel="noreferrer noopener">Jailbreaking a &lt;Kindle&gt;</a>`,
		"Old Kindle &amp; new tricks",
		"Picked at 06:41 today by Claude Opus 5.5 in 38 steps, 2 kept and 2 left out · next at 06:30 tomorrow",
		`href="https://curio.example.com/feed.xml"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if rec := get(srv.Handler(), "/day/2026-11-01"); rec.Code != 404 {
		t.Errorf("a day with no picks: %d", rec.Code)
	}
	if rec := get(srv.Handler(), "/day/not-a-date"); rec.Code != 404 {
		t.Errorf("a bad day: %d", rec.Code)
	}
}

func TestFeed(t *testing.T) {
	srv, _ := setup(t, "s3cret")
	rec := get(srv.Handler(), "/feed.xml?key=s3cret")
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/rss+xml") {
		t.Fatalf("content type %q", ct)
	}
	var doc struct {
		Channel struct {
			Title string `xml:"title"`
			Items []struct {
				Title       string `xml:"title"`
				Link        string `xml:"link"`
				GUID        string `xml:"guid"`
				Category    string `xml:"category"`
				Description string `xml:"description"`
				PubDate     string `xml:"pubDate"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if err := xml.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("feed isn't XML: %v\n%s", err, rec.Body.String())
	}
	items := doc.Channel.Items
	if len(items) != 2 {
		t.Fatalf("%d items", len(items))
	}
	first := items[0]
	if first.Title != "[FUN] Jailbreaking a <Kindle>" || first.Link != "https://blog.example/kindle" || first.Category != "FUN" {
		t.Errorf("first item = %+v", first)
	}
	if first.Description != "FUN · Some Blog · 1 Dec — Old Kindle & new tricks" {
		t.Errorf("description = %q", first.Description)
	}
	t1, _ := time.Parse(time.RFC1123Z, first.PubDate)
	t2, _ := time.Parse(time.RFC1123Z, items[1].PubDate)
	if !t1.After(t2) {
		t.Errorf("rank 1 should be the newer item: %s vs %s", first.PubDate, items[1].PubDate)
	}
	// The page links the feed with the key, ready to paste into a reader.
	page := get(srv.Handler(), "/?key=s3cret")
	page = get(srv.Handler(), "/", page.Result().Cookies()[0])
	if !strings.Contains(page.Body.String(), "feed.xml?key=s3cret") {
		t.Error("page doesn't offer the feed address with the key")
	}
}

func TestMetricsStayOffThePublicHandler(t *testing.T) {
	srv, _ := setup(t, "")
	if rec := get(srv.Handler(), "/metrics"); rec.Code != 404 {
		t.Fatalf("/metrics on the public handler: %d", rec.Code)
	}
	rec := get(srv.MetricsHandler(), "/metrics")
	body := rec.Body.String()
	for _, want := range []string{
		"curio_last_success_timestamp_seconds 1796280060\n",
		"curio_last_success_picks 2",
		"curio_last_run_success 1",
		`curio_runs_total{status="ok"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q:\n%s", want, body)
		}
	}
}

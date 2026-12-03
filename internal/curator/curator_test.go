package curator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/carbonarok/curio/internal/store"
)

var london, _ = time.LoadLocation("Europe/London")

// fakeClaude writes an executable that records its prompt, arguments and
// token, then prints output as claude -p --output-format json would.
func fakeClaude(t *testing.T, output string) (bin, dir string) {
	t.Helper()
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "output"), []byte(output), 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
cat > %[1]q/prompt
printf '%%s\n' "$@" > %[1]q/args
printf '%%s' "$CLAUDE_CODE_OAUTH_TOKEN" > %[1]q/token
printf '%%s' "$ACCESS_KEY" > %[1]q/access_key
cat %[1]q/output
`, dir)
	bin = filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, dir
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func sites(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/missing":
			http.NotFound(w, r)
		case "/robots-not-welcome":
			w.WriteHeader(http.StatusForbidden)
		default:
			fmt.Fprint(w, "<html>an article</html>")
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func success(picks string) string {
	return `{"type":"result","subtype":"success","is_error":false,"num_turns":42,"total_cost_usd":1.87,
	"result":"done","structured_output":{"picks":` + picks + `},
	"modelUsage":{"claude-haiku-5-5":{"costUSD":0.12},"claude-opus-5-5":{"costUSD":1.75}},
	"credential_expires_at":1812345678000}`
}

func TestCurateKeepsGoodNewWorkingLinksInClaudesOrder(t *testing.T) {
	srv := sites(t)
	picks := fmt.Sprintf(`[
		{"title":"Flashing a Kindle","source":"Some Blog","url":"%[1]s/kindle?utm_source=x#top","why":"Old Kindle, new life","tag":"FUN","published":"2026-12-01","evergreen":false},
		{"title":"EVPN at home","source":"","url":"%[1]s/evpn","why":"Your field, in a homelab","tag":"[WORK]","published":"Dec 1","evergreen":false},
		{"title":"Gone article","source":"X","url":"%[1]s/missing","why":"-","tag":"FUN","published":"","evergreen":false},
		{"title":"Shy site","source":"Y","url":"%[1]s/robots-not-welcome","why":"Real but refuses robots","tag":"WILDCARD","published":"","evergreen":true},
		{"title":"Kindle again","source":"Some Blog","url":"%[1]s/kindle/","why":"dup","tag":"FUN","published":"","evergreen":false},
		{"title":"Seen last week","source":"Z","url":"%[1]s/old-news","why":"-","tag":"FUN","published":"","evergreen":false},
		{"title":"Not a link","source":"Z","url":"ftp://example.com/x","why":"-","tag":"FUN","published":"","evergreen":false},
		{"title":"Odd tag","source":"Z","url":"%[1]s/odd","why":"-","tag":"NEWS","published":"","evergreen":false}
	]`, srv.URL)
	bin, dir := fakeClaude(t, success(picks))
	_, oldKey, _, _ := Normalize(srv.URL + "/old-news")

	c := New(Config{
		Brief: "Find me articles.", Bin: bin, Model: "opus", FallbackModel: "sonnet", MaxBudgetUSD: 8,
		Location: london, Checker: NewChecker(),
		Env: []string{"PATH=" + os.Getenv("PATH"), "CLAUDE_CODE_OAUTH_TOKEN=sk-ant-oat01-abc\n", "ACCESS_KEY=secret"},
	})
	now := time.Date(2026, 12, 3, 6, 30, 0, 0, time.UTC)
	out, err := c.Curate(context.Background(), now, History{Known: map[string]bool{oldKey: true}})
	if err != nil {
		t.Fatal(err)
	}

	var got []string
	for _, p := range out.Picks {
		got = append(got, fmt.Sprintf("%d %s %s", p.Rank, p.Tag, p.Title))
	}
	want := []string{"1 FUN Flashing a Kindle", "2 WORK EVPN at home", "3 WILDCARD Shy site"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("kept %q, want %q", got, want)
	}
	first := out.Picks[0]
	if first.URL != srv.URL+"/kindle" || first.Day != "2026-12-03" || first.Published != "2026-12-01" || first.Source != "Some Blog" {
		t.Errorf("first pick = %+v", first)
	}
	if out.Picks[1].Published != "" || out.Picks[1].Source != "127.0.0.1" {
		t.Errorf("an unparseable date is dropped and a missing source falls back to the domain: %+v", out.Picks[1])
	}

	reasons := map[string]string{}
	for _, d := range out.Dropped {
		reasons[d.Title] = d.Reason
	}
	for title, want := range map[string]string{
		"Gone article":   "page not found (404)",
		"Kindle again":   "listed twice",
		"Seen last week": "recommended before",
		"Not a link":     "not a usable link",
		"Odd tag":        `unknown tag "NEWS"`,
	} {
		if reasons[title] != want {
			t.Errorf("%s dropped for %q, want %q", title, reasons[title], want)
		}
	}

	if out.Model != "claude-opus-5-5" || out.Turns != 42 || out.CostUSD != 1.87 {
		t.Errorf("outcome = model %q turns %d cost %v", out.Model, out.Turns, out.CostUSD)
	}
	if want := time.UnixMilli(1812345678000).UTC(); !out.CredentialExpiresAt.Equal(want) {
		t.Errorf("credential expiry = %v, want %v", out.CredentialExpiresAt, want)
	}

	args := read(t, filepath.Join(dir, "args"))
	for _, want := range []string{"-p", "--json-schema", "--tools\nWebSearch,WebFetch", "--permission-mode\ndontAsk", "--model\nopus", "--fallback-model\nsonnet", "--max-budget-usd\n8.00"} {
		if !strings.Contains(args, want) {
			t.Errorf("claude args missing %q:\n%s", want, args)
		}
	}
	if tok := read(t, filepath.Join(dir, "token")); tok != "sk-ant-oat01-abc" {
		t.Errorf("token passed as %q (want it trimmed)", tok)
	}
	if k := read(t, filepath.Join(dir, "access_key")); k != "" {
		t.Errorf("curio's ACCESS_KEY leaked to claude: %q", k)
	}
	if p := read(t, filepath.Join(dir, "prompt")); !strings.HasPrefix(p, "Find me articles.") || !strings.Contains(p, "Today is Thursday 3 December 2026") {
		t.Errorf("prompt = %q", p)
	}
}

func TestCurateKeepsAtMostFifteen(t *testing.T) {
	srv := sites(t)
	var items []string
	for i := range 15 {
		items = append(items, fmt.Sprintf(`{"title":"A%d","source":"S","url":"%s/a%d","why":"w","tag":"FUN","published":"","evergreen":false}`, i, srv.URL, i))
	}
	bin, _ := fakeClaude(t, success("["+strings.Join(items, ",")+"]"))
	// The schema caps Claude at 15; this is the app's own cap if that ever slips.
	c := New(Config{Bin: bin, Model: "opus", Location: london, Checker: NewChecker()})
	out, err := c.Curate(context.Background(), time.Now(), History{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Picks) != 15 || out.Picks[14].Rank != 15 {
		t.Fatalf("kept %d picks", len(out.Picks))
	}
}

func TestCurateReportsWhyClaudeStopped(t *testing.T) {
	cases := map[string]struct{ output, want string }{
		"usage limit": {
			`{"type":"result","subtype":"error_during_execution","is_error":true,"api_error_status":429,"result":"Claude usage limit reached. Your limit will reset at 9am."}`,
			"claude stopped (error_during_execution), API status 429: Claude usage limit reached",
		},
		"not signed in": {
			`{"type":"result","subtype":"success","is_error":true,"result":"Invalid API key · Please run /login"}`,
			"Please run /login",
		},
		"no structured output": {
			`{"type":"result","subtype":"success","is_error":false,"result":"Here are your articles...","structured_output":null}`,
			"claude returned no structured picks",
		},
		"not json": {"Segmentation fault", "Segmentation fault"},
		"nothing usable": {
			success(`[{"title":"x","source":"s","url":"mailto:a@b.c","why":"w","tag":"FUN","published":"","evergreen":false}]`),
			"none of Claude's 1 picks could be kept: 1 not a usable link",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			bin, _ := fakeClaude(t, tc.output)
			c := New(Config{Bin: bin, Model: "opus", Checker: NewChecker()})
			_, err := c.Curate(context.Background(), time.Now(), History{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestPromptCarriesHistoryAndSiteCounts(t *testing.T) {
	today := time.Date(2026, 12, 10, 6, 30, 0, 0, london)
	recent := []store.Pick{
		{Day: "2026-12-09", Tag: "FUN", Title: "Pi clock", Domain: "hackaday.com", URL: "https://hackaday.com/pi-clock"},
		{Day: "2026-12-08", Tag: "WORK", Title: "Go 1.26 iterators", Domain: "go.dev", URL: "https://go.dev/blog/x"},
		{Day: "2026-12-05", Tag: "FUN", Title: "SDR satellites", Domain: "hackaday.com", URL: "https://hackaday.com/sdr"},
		{Day: "2026-11-25", Tag: "FUN", Title: "Old one", Domain: "lwn.net", URL: "https://lwn.net/x"},
	}
	p := Prompt("Brief.", today, recent)
	for _, want := range []string{
		"Today is Thursday 10 December 2026. \"The last 7 days\" means published on or after Thursday 3 December 2026.",
		"- 2026-12-09 [FUN] Pi clock (hackaday.com) https://hackaday.com/pi-clock",
		"- 2026-11-25 [FUN] Old one (lwn.net) https://lwn.net/x",
		"hackaday.com 2, go.dev 1\n",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "lwn.net 1") {
		t.Error("a site picked more than 7 days ago shouldn't count towards this week's sites")
	}
	if first := Prompt("Brief.", today, nil); !strings.Contains(first, "this is the first day") {
		t.Errorf("first-day prompt = %q", first)
	}
}

func TestNormalize(t *testing.T) {
	cases := []struct{ in, clean, key, domain string }{
		{"https://www.Example.com/a/b/?utm_source=rss&id=3#comments", "https://www.example.com/a/b/?id=3", "example.com/a/b?id=3", "example.com"},
		{"http://example.com/a/b", "http://example.com/a/b", "example.com/a/b", "example.com"},
		{"https://blog.example.co.uk/post?fbclid=1", "https://blog.example.co.uk/post", "blog.example.co.uk/post", "blog.example.co.uk"},
	}
	for _, tc := range cases {
		clean, key, domain, err := Normalize(tc.in)
		if err != nil || clean != tc.clean || key != tc.key || domain != tc.domain {
			t.Errorf("Normalize(%q) = %q %q %q %v; want %q %q %q", tc.in, clean, key, domain, err, tc.clean, tc.key, tc.domain)
		}
	}
	for _, bad := range []string{"", "javascript:alert(1)", "https:///nohost", "https://localhost/x", "not a url"} {
		if _, _, _, err := Normalize(bad); err == nil {
			t.Errorf("Normalize(%q) should fail", bad)
		}
	}
}

func TestSchemaIsValidJSON(t *testing.T) {
	var v map[string]any
	if err := json.Unmarshal([]byte(Schema), &v); err != nil {
		t.Fatal(err)
	}
}

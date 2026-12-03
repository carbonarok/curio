// Package curator asks Claude Code to research the day's picks against the
// reader's brief, then checks what comes back before it's kept.
package curator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/carbonarok/curio/internal/store"
)

const (
	dateLayout = "2006-01-02"
	maxPicks   = 15
)

// Config says how to run Claude Code. Authentication comes from its
// environment: CLAUDE_CODE_OAUTH_TOKEN (a Claude subscription, from
// `claude setup-token`) or ANTHROPIC_API_KEY.
type Config struct {
	Brief         string
	Bin           string // the claude executable
	Model         string // "opus", "sonnet" or a full model ID
	FallbackModel string // used when Model is overloaded; "" for none
	MaxBudgetUSD  float64
	Timeout       time.Duration
	Location      *time.Location
	Env           []string // the claude process's environment; nil means this process's
	Checker       Checker
}

type Curator struct{ Config }

func New(cfg Config) *Curator { return &Curator{cfg} }

// History is what earlier days already recommended.
type History struct {
	Recent []store.Pick    // shown to Claude so it can avoid the same stories and sites
	Known  map[string]bool // every key ever picked: never kept twice
}

// Drop is a pick Claude returned that wasn't kept, and why.
type Drop struct {
	Title, URL, Reason string
}

// Outcome is a successful run's picks and what it took.
type Outcome struct {
	Picks               []store.Pick
	Dropped             []Drop
	Model               string
	CostUSD             float64
	Turns               int
	CredentialExpiresAt time.Time
}

// Schema is the shape Claude Code must return (--json-schema).
const Schema = `{
  "type": "object",
  "properties": {
    "picks": {
      "type": "array",
      "minItems": 1,
      "maxItems": 15,
      "items": {
        "type": "object",
        "properties": {
          "title": {"type": "string"},
          "source": {"type": "string", "description": "The publication or blog's name"},
          "url": {"type": "string", "description": "The article's own address"},
          "why": {"type": "string", "description": "One line on why the reader would care"},
          "tag": {"type": "string", "enum": ["FUN", "WORK", "WILDCARD"]},
          "published": {"type": "string", "description": "YYYY-MM-DD as the article shows it, or empty"},
          "evergreen": {"type": "boolean", "description": "Older than 7 days, included on purpose"}
        },
        "required": ["title", "source", "url", "why", "tag", "published", "evergreen"],
        "additionalProperties": false
      }
    }
  },
  "required": ["picks"],
  "additionalProperties": false
}`

type answer struct {
	Picks []struct {
		Title     string `json:"title"`
		Source    string `json:"source"`
		URL       string `json:"url"`
		Why       string `json:"why"`
		Tag       string `json:"tag"`
		Published string `json:"published"`
		Evergreen bool   `json:"evergreen"`
	} `json:"picks"`
}

// Curate researches today's picks. now decides "today" in c.Location.
func (c *Curator) Curate(ctx context.Context, now time.Time, h History) (Outcome, error) {
	local := now.In(c.location())
	res, err := c.ask(ctx, Prompt(c.Brief, local, h.Recent))
	if err != nil {
		return Outcome{}, err
	}
	var ans answer
	if err := json.Unmarshal(res.StructuredOutput, &ans); err != nil {
		return Outcome{}, fmt.Errorf("claude's answer isn't the expected shape: %w", err)
	}
	picks, dropped := c.vet(ctx, local.Format(dateLayout), ans, h.Known)
	if len(picks) == 0 {
		return Outcome{}, fmt.Errorf("none of Claude's %d picks could be kept: %s", len(ans.Picks), summarize(dropped))
	}
	return Outcome{
		Picks:               picks,
		Dropped:             dropped,
		Model:               res.model(),
		CostUSD:             res.TotalCostUSD,
		Turns:               res.NumTurns,
		CredentialExpiresAt: res.credentialExpiry(),
	}, nil
}

// Prompt is the brief plus today's date and what was recommended recently.
func Prompt(brief string, today time.Time, recent []store.Pick) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(brief))
	b.WriteString("\n\n---\n\nNotes from the app that runs this every morning:\n\n")
	fmt.Fprintf(&b, "- Today is %s. \"The last 7 days\" means published on or after %s.\n",
		today.Format("Monday 2 January 2006"), today.AddDate(0, 0, -7).Format("Monday 2 January 2006"))
	b.WriteString(`- Open each article with WebFetch before you pick it, and give the article's own address: not a homepage, tag page, search result or an aggregator's link to it. Leave out anything you couldn't open, anything paywalled, and anything that turned out older than it looked.
- "source" is the publication or blog's name. "why" is the one line on why I'd care, without the tag. "tag" is FUN, WORK or WILDCARD. "published" is the date the article shows, as YYYY-MM-DD, or empty if it shows none. Set "evergreen" for a pick older than 7 days that you're including on purpose.
- Return the picks best first.
`)

	if len(recent) == 0 {
		b.WriteString("\nNothing has been recommended yet: this is the first day.\n")
		return b.String()
	}
	b.WriteString("\nAlready recommended. Don't pick these again, or another write-up of the same story:\n")
	for _, p := range recent {
		fmt.Fprintf(&b, "- %s [%s] %s (%s) %s\n", p.Day, p.Tag, p.Title, p.Domain, p.URL)
	}
	weekAgo := today.AddDate(0, 0, -7).Format(dateLayout)
	counts := map[string]int{}
	for _, p := range recent {
		if p.Day >= weekAgo {
			counts[p.Domain]++
		}
	}
	if len(counts) > 0 {
		domains := make([]string, 0, len(counts))
		for d := range counts {
			domains = append(domains, d)
		}
		sort.Slice(domains, func(i, j int) bool {
			if counts[domains[i]] != counts[domains[j]] {
				return counts[domains[i]] > counts[domains[j]]
			}
			return domains[i] < domains[j]
		})
		parts := make([]string, len(domains))
		for i, d := range domains {
			parts[i] = fmt.Sprintf("%s %d", d, counts[d])
		}
		b.WriteString("\nSites picked in the last 7 days, with how many picks each. Favour others:\n")
		b.WriteString(strings.Join(parts, ", "))
		b.WriteString("\n")
	}
	return b.String()
}

// vet keeps the picks that are well-formed, new and lead somewhere, ranked
// in Claude's order.
func (c *Curator) vet(ctx context.Context, day string, ans answer, known map[string]bool) ([]store.Pick, []Drop) {
	var candidates []store.Pick
	var dropped []Drop
	seen := map[string]bool{}
	for _, a := range ans.Picks {
		drop := func(reason string) { dropped = append(dropped, Drop{a.Title, a.URL, reason}) }
		title := strings.TrimSpace(a.Title)
		if title == "" {
			drop("no title")
			continue
		}
		clean, key, domain, err := Normalize(a.URL)
		if err != nil {
			drop("not a usable link")
			continue
		}
		tag := strings.ToUpper(strings.Trim(a.Tag, "[] "))
		if tag != "FUN" && tag != "WORK" && tag != "WILDCARD" {
			drop(fmt.Sprintf("unknown tag %q", a.Tag))
			continue
		}
		if known[key] {
			drop("recommended before")
			continue
		}
		if seen[key] {
			drop("listed twice")
			continue
		}
		seen[key] = true
		published := strings.TrimSpace(a.Published)
		if _, err := time.Parse(dateLayout, published); err != nil {
			published = ""
		}
		source := strings.TrimSpace(a.Source)
		if source == "" {
			source = domain
		}
		candidates = append(candidates, store.Pick{
			Day: day, Tag: tag, Title: title, Source: source, URL: clean, Key: key, Domain: domain,
			Why: strings.TrimSpace(a.Why), Published: published, Evergreen: a.Evergreen,
		})
	}

	links := make([]string, len(candidates))
	for i, p := range candidates {
		links[i] = p.URL
	}
	reasons := c.Checker.Gone(ctx, links)
	var picks []store.Pick
	for i, p := range candidates {
		if reasons[i] != "" {
			dropped = append(dropped, Drop{p.Title, p.URL, reasons[i]})
			continue
		}
		if len(picks) == maxPicks {
			dropped = append(dropped, Drop{p.Title, p.URL, "more than 15 picks"})
			continue
		}
		p.Rank = len(picks) + 1
		picks = append(picks, p)
	}
	return picks, dropped
}

// result is the part of `claude -p --output-format json` used here.
type result struct {
	Subtype             string                     `json:"subtype"`
	IsError             bool                       `json:"is_error"`
	Result              string                     `json:"result"`
	StructuredOutput    json.RawMessage            `json:"structured_output"`
	TotalCostUSD        float64                    `json:"total_cost_usd"`
	NumTurns            int                        `json:"num_turns"`
	APIErrorStatus      json.RawMessage            `json:"api_error_status"`
	ModelUsage          map[string]json.RawMessage `json:"modelUsage"`
	CredentialExpiresAt json.RawMessage            `json:"credential_expires_at"`
}

func (c *Curator) ask(ctx context.Context, prompt string) (result, error) {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 45 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// An empty working directory: no CLAUDE.md or project settings to pick up.
	dir, err := os.MkdirTemp("", "curio-run-")
	if err != nil {
		return result{}, err
	}
	defer os.RemoveAll(dir)

	bin := c.Bin
	if bin == "" {
		bin = "claude"
	}
	cmd := exec.CommandContext(ctx, bin, c.args()...)
	cmd.Dir = dir
	cmd.Env = c.env()
	cmd.Stdin = strings.NewReader(prompt)
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 15 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	var res result
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		if ctx.Err() != nil {
			return result{}, fmt.Errorf("claude didn't finish within %s", timeout)
		}
		return result{}, fmt.Errorf("claude failed (%v): %s", runErr, tail(stderr.String()+stdout.String(), 400))
	}
	if res.IsError || res.Subtype != "success" {
		msg := "claude stopped"
		if res.Subtype != "" && res.Subtype != "success" {
			msg += " (" + res.Subtype + ")"
		}
		if s := strings.Trim(string(res.APIErrorStatus), `"`); s != "" && s != "null" {
			msg += ", API status " + s
		}
		if r := strings.TrimSpace(res.Result); r != "" {
			msg += ": " + tail(r, 400)
		}
		if strings.Contains(res.Result, "/login") {
			msg += " (set CLAUDE_CODE_OAUTH_TOKEN from `claude setup-token`)"
		}
		return result{}, errors.New(msg)
	}
	if len(res.StructuredOutput) == 0 || string(res.StructuredOutput) == "null" {
		return result{}, fmt.Errorf("claude returned no structured picks: %s", tail(res.Result, 400))
	}
	return res, nil
}

func (c *Curator) args() []string {
	args := []string{
		"-p",
		"--model", c.Model,
		"--output-format", "json",
		"--json-schema", Schema,
		// Web search and web fetch only: no shell, no files.
		"--tools", "WebSearch,WebFetch",
		"--allowedTools", "WebSearch,WebFetch",
		"--permission-mode", "dontAsk",
		"--no-session-persistence",
		"--strict-mcp-config",
	}
	if c.FallbackModel != "" {
		args = append(args, "--fallback-model", c.FallbackModel)
	}
	if c.MaxBudgetUSD > 0 {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(c.MaxBudgetUSD, 'f', 2, 64))
	}
	return args
}

func (c *Curator) env() []string {
	env := c.Env
	if env == nil {
		env = os.Environ()
	}
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		switch name {
		case "ACCESS_KEY": // curio's own secret: claude has no use for it
			continue
		case "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY":
			// Secrets pasted into Vault often carry a trailing newline.
			kv = name + "=" + strings.TrimSpace(value)
		}
		out = append(out, kv)
	}
	return append(out, "DISABLE_AUTOUPDATER=1")
}

func (c *Curator) location() *time.Location {
	if c.Location == nil {
		return time.UTC
	}
	return c.Location
}

// model names the model that did the run: the one that cost the most (web
// pages are read with a smaller one).
func (r result) model() string {
	best, bestCost := "", -1.0
	for name, raw := range r.ModelUsage {
		var u struct {
			CostUSD float64 `json:"costUSD"`
		}
		json.Unmarshal(raw, &u)
		if u.CostUSD > bestCost || (u.CostUSD == bestCost && name < best) {
			best, bestCost = name, u.CostUSD
		}
	}
	return best
}

func (r result) credentialExpiry() time.Time {
	raw := strings.TrimSpace(string(r.CredentialExpiresAt))
	if raw == "" || raw == "null" {
		return time.Time{}
	}
	if n, err := strconv.ParseFloat(raw, 64); err == nil {
		if n > 1e12 { // milliseconds
			return time.UnixMilli(int64(n)).UTC()
		}
		return time.Unix(int64(n), 0).UTC()
	}
	var s string
	if json.Unmarshal([]byte(raw), &s) == nil {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func summarize(dropped []Drop) string {
	counts := map[string]int{}
	var order []string
	for _, d := range dropped {
		if counts[d.Reason] == 0 {
			order = append(order, d.Reason)
		}
		counts[d.Reason]++
	}
	parts := make([]string, len(order))
	for i, r := range order {
		parts[i] = fmt.Sprintf("%d %s", counts[r], r)
	}
	return strings.Join(parts, ", ")
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

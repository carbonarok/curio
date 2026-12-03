// Package web serves the picks as a page and an RSS feed, and the app's
// metrics on a separate listener.
package web

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/xml"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/carbonarok/curio/internal/store"
)

//go:embed templates/*.html
var templates embed.FS

var page = template.Must(template.ParseFS(templates, "templates/page.html"))

const (
	dateLayout = "2006-01-02"
	cookieName = "curio_key"
	feedDays   = 14
)

type Server struct {
	Store     *store.Store
	BaseURL   string // public address, e.g. https://curio.example.com
	AccessKey string // when set, required as ?key= or the cookie it sets
	Location  *time.Location
	Next      func(time.Time) time.Time // next scheduled run; nil when unscheduled
	Log       *slog.Logger
	Now       func() time.Time
}

// Handler serves the site.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	})
	mux.Handle("GET /{$}", s.guard(http.HandlerFunc(s.latest)))
	mux.Handle("GET /day/{day}", s.guard(http.HandlerFunc(s.day)))
	mux.Handle("GET /feed.xml", s.guard(http.HandlerFunc(s.feed)))
	return headers(mux)
}

func headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Robots-Tag", "noindex, nofollow")
		// The page's address can carry the access key; don't hand it to the
		// sites the picks link to.
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

// guard admits requests carrying the access key. A page visited with ?key=
// sets a cookie and redirects to the same page without it; the feed keeps
// the key in its address, which is how feed readers send it.
func (s *Server) guard(next http.Handler) http.Handler {
	if s.AccessKey == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if key := r.URL.Query().Get("key"); key != "" && s.keyOK(key) {
			if r.URL.Path == "/feed.xml" {
				next.ServeHTTP(w, r)
				return
			}
			http.SetCookie(w, &http.Cookie{
				Name: cookieName, Value: key, Path: "/", MaxAge: 400 * 24 * 3600,
				HttpOnly: true, Secure: strings.HasPrefix(s.BaseURL, "https://"), SameSite: http.SameSiteLaxMode,
			})
			u := *r.URL
			q := u.Query()
			q.Del("key")
			u.RawQuery = q.Encode()
			http.Redirect(w, r, u.RequestURI(), http.StatusSeeOther)
			return
		}
		if c, err := r.Cookie(cookieName); err == nil && s.keyOK(c.Value) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprintln(w, "curio is private. Open it once with ?key=… and this browser will remember.")
	})
}

func (s *Server) keyOK(k string) bool {
	return subtle.ConstantTimeCompare([]byte(k), []byte(s.AccessKey)) == 1
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) latest(w http.ResponseWriter, r *http.Request) {
	days, err := s.Store.Days(r.Context(), 1)
	if err != nil {
		s.fail(w, err)
		return
	}
	day := ""
	if len(days) > 0 {
		day = days[0]
	}
	s.render(w, r, day)
}

func (s *Server) day(w http.ResponseWriter, r *http.Request) {
	day := r.PathValue("day")
	if _, err := time.Parse(dateLayout, day); err != nil {
		http.NotFound(w, r)
		return
	}
	picks, err := s.Store.DayPicks(r.Context(), day)
	if err != nil {
		s.fail(w, err)
		return
	}
	if len(picks) == 0 {
		http.NotFound(w, r)
		return
	}
	s.render(w, r, day)
}

type pageData struct {
	Heading string
	Picks   []pickView
	Days    []dayView
	Status  string
	Failed  bool
	FeedURL string
}

type pickView struct {
	store.Pick
	TagClass  string
	Published string
}

type dayView struct {
	Day, Label string
	Current    bool
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, day string) {
	ctx := r.Context()
	now := s.now().In(s.Location)
	data := pageData{Heading: "Nothing yet", FeedURL: s.feedURL()}
	if day != "" {
		picks, err := s.Store.DayPicks(ctx, day)
		if err != nil {
			s.fail(w, err)
			return
		}
		data.Heading = s.dayLabel(day, now, true)
		for _, p := range picks {
			data.Picks = append(data.Picks, pickView{Pick: p, TagClass: strings.ToLower(p.Tag), Published: s.published(p.Published, now)})
		}
	}
	days, err := s.Store.Days(ctx, 14)
	if err != nil {
		s.fail(w, err)
		return
	}
	for _, d := range days {
		data.Days = append(data.Days, dayView{Day: d, Label: s.dayLabel(d, now, false), Current: d == day})
	}
	data.Status, data.Failed = s.status(ctx, now)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := page.Execute(w, data); err != nil {
		s.Log.Error("render", "err", err)
	}
}

func (s *Server) dayLabel(day string, now time.Time, long bool) string {
	t, err := time.ParseInLocation(dateLayout, day, s.Location)
	if err != nil {
		return day
	}
	today := now.Format(dateLayout)
	switch {
	case day == today && long:
		return "Today, " + t.Format("Monday 2 January")
	case day == today:
		return "Today"
	case day == now.AddDate(0, 0, -1).Format(dateLayout) && !long:
		return "Yesterday"
	case long:
		return t.Format("Monday 2 January 2006")
	default:
		return t.Format("Mon 2 Jan")
	}
}

func (s *Server) published(day string, now time.Time) string {
	t, err := time.ParseInLocation(dateLayout, day, s.Location)
	if err != nil {
		return ""
	}
	if t.Year() == now.Year() {
		return t.Format("2 Jan")
	}
	return t.Format("2 Jan 2006")
}

// status is one line about the last run and the next one.
func (s *Server) status(ctx context.Context, now time.Time) (string, bool) {
	var parts []string
	failed := false
	last, ok, err := s.Store.LastRun(ctx)
	switch {
	case err != nil:
		parts = append(parts, "Couldn't read the run history")
	case !ok:
		parts = append(parts, "No runs yet")
	case last.Status == store.StatusRunning:
		parts = append(parts, "Researching now, started "+clock(last.StartedAt.In(s.Location), now))
	case last.Status == store.StatusFailed:
		failed = true
		parts = append(parts, fmt.Sprintf("Last run failed %s: %s", clock(last.FinishedAt.In(s.Location), now), last.Error))
	default:
		parts = append(parts, fmt.Sprintf("Picked %s by %s in %d steps, %d kept and %d left out",
			clock(last.FinishedAt.In(s.Location), now), modelName(last.Model), last.Turns, last.Picks, last.Dropped))
	}
	if s.Next != nil {
		parts = append(parts, "next "+clock(s.Next(now).In(s.Location), now))
	}
	return strings.Join(parts, " · "), failed
}

func clock(t, now time.Time) string {
	switch t.Format(dateLayout) {
	case now.Format(dateLayout):
		return "at " + t.Format("15:04") + " today"
	case now.AddDate(0, 0, 1).Format(dateLayout):
		return "at " + t.Format("15:04") + " tomorrow"
	case now.AddDate(0, 0, -1).Format(dateLayout):
		return "at " + t.Format("15:04") + " yesterday"
	}
	return "on " + t.Format("2 Jan at 15:04")
}

// modelName turns claude-opus-5-5 into "Claude Opus 5.5".
func modelName(id string) string {
	parts := strings.Split(strings.TrimPrefix(id, "claude-"), "-")
	if len(parts) < 2 || id == "" {
		if id == "" {
			return "Claude"
		}
		return id
	}
	return "Claude " + strings.ToUpper(parts[0][:1]) + parts[0][1:] + " " + strings.Join(parts[1:], ".")
}

func (s *Server) feedURL() string {
	u := strings.TrimSuffix(s.BaseURL, "/") + "/feed.xml"
	if s.AccessKey != "" {
		u += "?key=" + url.QueryEscape(s.AccessKey)
	}
	return u
}

type rss struct {
	XMLName xml.Name `xml:"rss"`
	Version string   `xml:"version,attr"`
	Atom    string   `xml:"xmlns:atom,attr"`
	Channel channel  `xml:"channel"`
}

type channel struct {
	Title         string   `xml:"title"`
	Link          string   `xml:"link"`
	Description   string   `xml:"description"`
	Language      string   `xml:"language"`
	LastBuildDate string   `xml:"lastBuildDate,omitempty"`
	TTL           int      `xml:"ttl"`
	Self          atomLink `xml:"atom:link"`
	Items         []item   `xml:"item"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
	Type string `xml:"type,attr"`
}

type item struct {
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	GUID        guid   `xml:"guid"`
	Category    string `xml:"category"`
	Description string `xml:"description"`
	PubDate     string `xml:"pubDate"`
}

type guid struct {
	IsPermaLink bool   `xml:"isPermaLink,attr"`
	Value       string `xml:",chardata"`
}

func (s *Server) feed(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	base := strings.TrimSuffix(s.BaseURL, "/")
	doc := rss{Version: "2.0", Atom: "http://www.w3.org/2005/Atom", Channel: channel{
		Title:       "curio",
		Link:        base + "/",
		Description: "Things worth reading, picked each morning by Claude.",
		Language:    "en-gb",
		TTL:         60,
		Self:        atomLink{Href: base + "/feed.xml", Rel: "self", Type: "application/rss+xml"},
	}}
	days, err := s.Store.Days(ctx, feedDays)
	if err != nil {
		s.fail(w, err)
		return
	}
	if len(days) > 0 {
		picks, err := s.Store.PicksBetween(ctx, days[len(days)-1], "9999-12-31")
		if err != nil {
			s.fail(w, err)
			return
		}
		now := s.now().In(s.Location)
		for _, p := range picks {
			// The run's time, a second earlier for each rank, so readers that
			// sort by date keep the day's order.
			when := p.CreatedAt.Add(-time.Duration(p.Rank) * time.Second)
			desc := p.Tag + " · " + p.Source
			if pub := s.published(p.Published, now); pub != "" {
				desc += " · " + pub
			}
			if p.Why != "" {
				desc += " — " + p.Why
			}
			doc.Channel.Items = append(doc.Channel.Items, item{
				Title:       "[" + p.Tag + "] " + p.Title,
				Link:        p.URL,
				GUID:        guid{IsPermaLink: true, Value: p.URL},
				Category:    p.Tag,
				Description: desc,
				PubDate:     when.UTC().Format(time.RFC1123Z),
			})
		}
		if len(picks) > 0 {
			doc.Channel.LastBuildDate = picks[0].CreatedAt.UTC().Format(time.RFC1123Z)
		}
	}
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	fmt.Fprint(w, xml.Header)
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	if err := enc.Encode(doc); err != nil {
		s.Log.Error("feed", "err", err)
	}
}

// MetricsHandler serves Prometheus metrics. It belongs on a listener the
// Ingress doesn't route to.
func (s *Server) MetricsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		var b strings.Builder
		gauge := func(name, help string, v float64) {
			fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n%s %s\n", name, help, name, name, strconv.FormatFloat(v, 'f', -1, 64))
		}
		if good, ok, err := s.Store.LastSuccess(ctx); err == nil && ok {
			gauge("curio_last_success_timestamp_seconds", "When the last successful curation run finished.", float64(good.FinishedAt.Unix()))
			gauge("curio_last_success_picks", "Picks kept by the last successful run.", float64(good.Picks))
			gauge("curio_last_success_dropped", "Picks the last successful run left out.", float64(good.Dropped))
			gauge("curio_last_success_cost_usd", "What the last successful run would cost at API prices.", good.CostUSD)
			if !good.CredentialExpiresAt.IsZero() {
				gauge("curio_claude_credential_expiry_timestamp_seconds", "When Claude Code's sign-in runs out, as it last reported.", float64(good.CredentialExpiresAt.Unix()))
			}
		}
		if last, ok, err := s.Store.LastRun(ctx); err == nil && ok {
			gauge("curio_run_in_progress", "1 while a curation run is under way.", b2f(last.Status == store.StatusRunning))
			if last.Status != store.StatusRunning {
				gauge("curio_last_run_success", "1 if the most recent finished run succeeded.", b2f(last.Status == store.StatusOK))
			}
		}
		if counts, err := s.Store.RunCounts(ctx); err == nil {
			b.WriteString("# HELP curio_runs_total Curation runs by how they ended.\n# TYPE curio_runs_total counter\n")
			for _, st := range []string{store.StatusOK, store.StatusFailed} {
				fmt.Fprintf(&b, "curio_runs_total{status=%q} %d\n", st, counts[st])
			}
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		fmt.Fprint(w, b.String())
	})
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	s.Log.Error("request", "err", err)
	http.Error(w, "Something went wrong reading the picks.", http.StatusInternalServerError)
}

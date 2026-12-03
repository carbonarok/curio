// curio researches a handful of articles worth reading each morning with
// Claude Code, and serves them as a page and an RSS feed.
//
//	curio serve               the site, the feed and the daily schedule
//	curio curate [-dry-run]   research today's picks now
//	curio prompt              print what Claude would be asked today
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // any TIMEZONE, without relying on the image's zoneinfo

	"github.com/carbonarok/curio"
	"github.com/carbonarok/curio/internal/curator"
	"github.com/carbonarok/curio/internal/schedule"
	"github.com/carbonarok/curio/internal/store"
	"github.com/carbonarok/curio/internal/web"
)

var version = "dev"

const dateLayout = "2006-01-02"

type config struct {
	listen, metrics, dataDir, baseURL, accessKey string
	loc                                          *time.Location
	at                                           string
	bin, model, fallback                         string
	budget                                       float64
	timeout                                      time.Duration
	promptFile                                   string // "" means the example brief
}

// brief returns the reader's brief, read afresh so an edited PROMPT_FILE
// applies from the next run without a restart.
func (c config) brief() (string, error) {
	if c.promptFile == "" {
		return curio.ExampleBrief, nil
	}
	b, err := os.ReadFile(c.promptFile)
	if err != nil {
		return "", fmt.Errorf("PROMPT_FILE: %w", err)
	}
	if strings.TrimSpace(string(b)) == "" {
		return "", fmt.Errorf("PROMPT_FILE %s is empty", c.promptFile)
	}
	return string(b), nil
}

func env(name, def string) string {
	if v, ok := os.LookupEnv(name); ok {
		return strings.TrimSpace(v)
	}
	return def
}

func load() (config, error) {
	c := config{
		listen:     env("LISTEN_ADDR", ":8080"),
		metrics:    env("METRICS_ADDR", ":9090"),
		dataDir:    env("DATA_DIR", "data"),
		baseURL:    env("BASE_URL", "http://localhost:8080"),
		accessKey:  env("ACCESS_KEY", ""),
		at:         env("CURATE_AT", "06:30"),
		bin:        env("CLAUDE_BIN", "claude"),
		model:      env("CLAUDE_MODEL", "opus"),
		fallback:   env("CLAUDE_FALLBACK_MODEL", "sonnet"),
		promptFile: env("PROMPT_FILE", ""),
	}
	var err error
	if c.loc, err = time.LoadLocation(env("TIMEZONE", "UTC")); err != nil {
		return c, err
	}
	if c.budget, err = strconv.ParseFloat(env("CLAUDE_MAX_BUDGET_USD", "10"), 64); err != nil {
		return c, fmt.Errorf("CLAUDE_MAX_BUDGET_USD: %w", err)
	}
	if c.timeout, err = time.ParseDuration(env("CURATE_TIMEOUT", "45m")); err != nil {
		return c, fmt.Errorf("CURATE_TIMEOUT: %w", err)
	}
	// Fail at startup, not at 06:30, if the brief can't be read.
	if _, err := c.brief(); err != nil {
		return c, err
	}
	return c, nil
}

type app struct {
	cfg     config
	store   *store.Store
	curator *curator.Curator
	log     *slog.Logger
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	cfg, err := load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "curio:", err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch cmd {
	case "serve":
		err = serve(ctx, cfg, log)
	case "curate":
		err = curateNow(ctx, cfg, log, os.Args[2:])
	case "prompt":
		err = printPrompt(ctx, cfg)
	case "version":
		fmt.Println(version)
	default:
		err = fmt.Errorf("unknown command %q: want serve, curate, prompt or version", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "curio:", err)
		os.Exit(1)
	}
}

func open(cfg config, log *slog.Logger) (*app, error) {
	if err := os.MkdirAll(cfg.dataDir, 0o700); err != nil {
		return nil, err
	}
	st, err := store.Open(filepath.Join(cfg.dataDir, "curio.db"))
	if err != nil {
		return nil, err
	}
	cur := curator.New(curator.Config{
		Bin: cfg.bin, Model: cfg.model, FallbackModel: cfg.fallback,
		MaxBudgetUSD: cfg.budget, Timeout: cfg.timeout, Location: cfg.loc, Checker: curator.NewChecker(),
	})
	return &app{cfg: cfg, store: st, curator: cur, log: log}, nil
}

// prepare loads the brief afresh and returns what Claude is shown, and kept
// from repeating, for today.
func (a *app) prepare(ctx context.Context, now time.Time) (curator.History, string, error) {
	day := now.In(a.cfg.loc).Format(dateLayout)
	brief, err := a.cfg.brief()
	if err != nil {
		return curator.History{}, day, err
	}
	a.curator.Brief = brief
	from := now.In(a.cfg.loc).AddDate(0, 0, -21).Format(dateLayout)
	recent, err := a.store.PicksBetween(ctx, from, day)
	if err != nil {
		return curator.History{}, day, err
	}
	known, err := a.store.KnownKeys(ctx, day)
	return curator.History{Recent: recent, Known: known}, day, err
}

// curate researches and records today's picks.
func (a *app) curate(ctx context.Context, now time.Time) error {
	h, day, err := a.prepare(ctx, now)
	if err != nil {
		return err
	}
	id, err := a.store.StartRun(ctx, day, a.cfg.model, now, a.cfg.timeout+5*time.Minute)
	if err != nil {
		return err
	}
	out, err := a.curator.Curate(ctx, now, h)
	// Record the outcome even when shutting down mid-run.
	save := context.WithoutCancel(ctx)
	if err != nil {
		if ferr := a.store.FailRun(save, id, err.Error(), time.Now()); ferr != nil {
			a.log.Error("recording a failed run", "err", ferr)
		}
		return err
	}
	for _, d := range out.Dropped {
		a.log.Info("left out", "title", d.Title, "url", d.URL, "reason", d.Reason)
	}
	a.log.Info("picks", "day", day, "kept", len(out.Picks), "left_out", len(out.Dropped),
		"model", out.Model, "turns", out.Turns, "api_equivalent_usd", out.CostUSD)
	return a.store.FinishRun(save, id, day, out.Picks, store.Outcome{
		Model: out.Model, Dropped: len(out.Dropped), CostUSD: out.CostUSD, Turns: out.Turns,
		CredentialExpiresAt: out.CredentialExpiresAt,
	}, time.Now())
}

func serve(ctx context.Context, cfg config, log *slog.Logger) error {
	a, err := open(cfg, log)
	if err != nil {
		return err
	}
	defer a.store.Close()
	if err := a.store.FailRunning(ctx, "cut short: the app restarted mid-run", time.Now()); err != nil {
		return err
	}

	site := &web.Server{Store: a.store, BaseURL: cfg.baseURL, AccessKey: cfg.accessKey, Location: cfg.loc, Log: log}
	if cfg.accessKey == "" {
		log.Warn("ACCESS_KEY is not set: the page and feed are open to anyone")
	}
	if cfg.at != "" && cfg.at != "off" {
		at, err := schedule.ParseClock(cfg.at)
		if err != nil {
			return err
		}
		s := &schedule.Scheduler{
			At: at, Location: cfg.loc, Attempts: 3, RetryAfter: 45 * time.Minute,
			Succeeded: a.store.Succeeded, Run: a.curate, Log: log,
		}
		site.Next = s.Next
		go s.Loop(ctx)
	} else {
		log.Info("not scheduled (CURATE_AT is off)")
	}

	servers := []*http.Server{
		{Addr: cfg.listen, Handler: site.Handler(), ReadHeaderTimeout: 10 * time.Second},
		{Addr: cfg.metrics, Handler: site.MetricsHandler(), ReadHeaderTimeout: 10 * time.Second},
	}
	errc := make(chan error, len(servers))
	for _, srv := range servers {
		go func() {
			log.Info("listening", "addr", srv.Addr)
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}()
	}
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, srv := range servers {
		srv.Shutdown(shutdown)
	}
	return nil
}

func curateNow(ctx context.Context, cfg config, log *slog.Logger, args []string) error {
	fs := flag.NewFlagSet("curate", flag.ContinueOnError)
	dry := fs.Bool("dry-run", false, "print the picks without saving them")
	if err := fs.Parse(args); err != nil {
		return err
	}
	a, err := open(cfg, log)
	if err != nil {
		return err
	}
	defer a.store.Close()
	now := time.Now()
	if !*dry {
		return a.curate(ctx, now)
	}
	h, _, err := a.prepare(ctx, now)
	if err != nil {
		return err
	}
	out, err := a.curator.Curate(ctx, now, h)
	if err != nil {
		return err
	}
	for _, p := range out.Picks {
		pub := ""
		if p.Published != "" {
			pub = " (" + p.Published + ")"
		}
		fmt.Printf("%2d. [%s] %s, %s%s\n    %s\n    %s\n", p.Rank, p.Tag, p.Title, p.Source, pub, p.URL, p.Why)
	}
	for _, d := range out.Dropped {
		fmt.Printf("left out: %s (%s) %s\n", d.Title, d.Reason, d.URL)
	}
	fmt.Printf("%s, %d steps, %.2f USD at API prices\n", out.Model, out.Turns, out.CostUSD)
	return nil
}

func printPrompt(ctx context.Context, cfg config) error {
	a, err := open(cfg, slog.Default())
	if err != nil {
		return err
	}
	defer a.store.Close()
	now := time.Now()
	h, _, err := a.prepare(ctx, now)
	if err != nil {
		return err
	}
	fmt.Print(curator.Prompt(a.curator.Brief, now.In(cfg.loc), h.Recent))
	return nil
}

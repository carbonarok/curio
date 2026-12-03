# curio

A personal reading list, researched fresh every morning by Claude.

You write a brief: what you're into, what you're not, how many picks you
want. Each morning curio hands it to [Claude Code](https://code.claude.com),
which searches the web, opens the candidates and returns 10–15 articles, each
tagged FUN, WORK or WILDCARD with a line on why you'd care. curio checks the
picks and publishes them as a small web page and an RSS feed.

It's a single Go binary with a SQLite file, built to run on one small
server or one Kubernetes pod.

## How a morning goes

1. At `CURATE_AT` (default 06:30 in `TIMEZONE`) the scheduler starts a run.
   If curio was down at that time, it runs as soon as it's back; a failed run
   is retried twice, 45 minutes apart.
2. curio builds the prompt: your brief unchanged, then today's date, the last
   three weeks of picks ("don't pick these again") and how often each site
   came up this week ("favour others"). `curio prompt` prints it.
3. It runs `claude -p` with only **WebSearch and WebFetch** (no shell, no
   files), in an empty directory, with a JSON schema for the answer and a
   spending cap (`CLAUDE_MAX_BUDGET_USD`, counted at API prices).
4. It keeps a pick only if the link is a real web address, hasn't been
   recommended before (ignoring tracking parameters, `www.` and trailing
   slashes) and doesn't 404. Sites that refuse robots still count as fine.
5. The day's picks replace any earlier run for the same day. The run, its
   model, step count and API-equivalent cost go in the run history.

## Quick start

You need a Claude subscription (Pro or Max) or an Anthropic API key.

```sh
git clone https://github.com/carbonarok/curio && cd curio
cp prompt.example.md prompt.md    # then make it yours
make dry-run                      # research today's picks now, with your own Claude Code login
make run                          # the site on http://localhost:8080, curating each morning
```

`make` uses `prompt.md` if it exists and the example otherwise. `prompt.md`
is git-ignored, so your brief stays yours.

### In a container

```sh
docker build -t curio .
claude setup-token                # prints a long-lived token for your subscription
docker run -d --name curio -p 8080:8080 \
  -e CLAUDE_CODE_OAUTH_TOKEN=sk-ant-oat01-... \
  -e ACCESS_KEY="$(openssl rand -hex 16)" \
  -e BASE_URL=http://localhost:8080 \
  -e TIMEZONE=Europe/London \
  -e PROMPT_FILE=/config/prompt.md -v "$PWD/prompt.md:/config/prompt.md:ro" \
  -v curio-data:/data \
  curio
```

Then open `http://localhost:8080/?key=<ACCESS_KEY>`. The page's footer links
the feed address, key included, for your feed reader.

## Writing your brief

[`prompt.example.md`](prompt.example.md) is a complete example. A brief that
works well says:

- **what you're into**, from "most of the picks" down to "now and then";
  being specific ("ESP32 sensor builds", not "hardware") helps most;
- **what you want less of**: press releases, listicles, news you'd see
  anyway;
- **the style** you like: long hands-on write-ups, a mix of depths;
- **the output rules**: how many picks, the FUN / WORK / WILDCARD tags, how
  recent, how many different sites.

curio adds the date and the history itself, so the brief doesn't need to.
Keep the tags: the page, the feed and the JSON schema use them. curio reads
`PROMPT_FILE` again before every run, so an edit applies the next morning
without a restart.

## Claude: subscription or API key

curio runs the Claude Code CLI, which signs in with whichever it finds:

- `CLAUDE_CODE_OAUTH_TOKEN`, from `claude setup-token`: uses your **Claude
  subscription**, counting towards its usage like any Claude Code session.
  The token lasts a year. It's meant for your own use, so if you run curio
  for other people, use an API key.
- `ANTHROPIC_API_KEY`: billed to an Anthropic API account.

A run takes a few minutes and 50–70 steps. The model is `CLAUDE_MODEL`
(default `opus`); `sonnet` costs about half as much per run.

## Pages

| Path | What |
| --- | --- |
| `/` | the latest day's picks, with the last run's outcome and the next run |
| `/day/YYYY-MM-DD` | an earlier day |
| `/feed.xml` | RSS 2.0, the last 14 days of picks, rank 1 newest within a day |
| `/healthz` | liveness, no key needed |
| `:9090/metrics` | Prometheus, on its own port so it's easy to keep private |

With `ACCESS_KEY` set, everything except `/healthz` needs the key: open the
page once with `?key=…` (it moves to a cookie), and give feed readers
`/feed.xml?key=…`.

Useful metrics: `curio_last_success_timestamp_seconds` (alert when it's
more than a day old) and `curio_claude_credential_expiry_timestamp_seconds`
(alert before the token runs out).

## Configuration

| Variable | Default | |
| --- | --- | --- |
| `CLAUDE_CODE_OAUTH_TOKEN` | | from `claude setup-token`; or set `ANTHROPIC_API_KEY` |
| `PROMPT_FILE` | | your brief; unset uses `prompt.example.md` |
| `ACCESS_KEY` | | key for the page and feed; unset leaves them open |
| `BASE_URL` | `http://localhost:8080` | public address, for the feed's links |
| `CURATE_AT` | `06:30` | daily run time; `off` to disable |
| `TIMEZONE` | `UTC` | for `CURATE_AT` and "today", e.g. `Europe/London` |
| `CLAUDE_MODEL` | `opus` | alias or full model ID |
| `CLAUDE_FALLBACK_MODEL` | `sonnet` | when the main model is overloaded |
| `CLAUDE_MAX_BUDGET_USD` | `10` | per run, at API prices |
| `CURATE_TIMEOUT` | `45m` | per run |
| `DATA_DIR` | `data` (`/data` in the image) | where the SQLite file lives |
| `LISTEN_ADDR` / `METRICS_ADDR` | `:8080` / `:9090` | |

## Deploying

- **Run one copy.** The scheduler is in-process and the database is a
  SQLite file, so two copies would research the same morning and fight
  over the file. On Kubernetes, use one replica with the `Recreate`
  strategy and a `ReadWriteOnce` volume for `/data`.
- **Writable paths.** The image runs as a non-root user and works with a
  read-only root filesystem, given writable `/data`, `/tmp` and `$HOME`
  (`/home/curio`, where Claude Code keeps its config).
- **Network.** curio needs outbound HTTPS to Anthropic and to whatever sites
  Claude reads: WebFetch runs inside the container. If it shares a network
  with anything private, block private address ranges on egress so a link
  can't reach them.
- **The brief** can come from a mounted file (a Kubernetes Secret or
  ConfigMap updates in place, and curio picks it up on the next run).

The image bundles Claude Code's native Linux build, pinned by version and
SHA-256 in the `Dockerfile`. To move to a newer version, take the
`linux-x64` and `linux-arm64` checksums from
`https://downloads.claude.ai/claude-code-releases/<version>/manifest.json`.

## Development

```sh
make test       # unit tests; a fake claude stands in for the real one
make prompt     # print what Claude would be asked today
```

## Licence

[AGPL-3.0](LICENSE).

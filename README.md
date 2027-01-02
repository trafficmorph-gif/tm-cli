# TrafficMorph CLI

```
████████╗██████╗  █████╗ ███████╗███████╗██╗ ██████╗
╚══██╔══╝██╔══██╗██╔══██╗██╔════╝██╔════╝██║██╔════╝
   ██║   ██████╔╝███████║█████╗  █████╗  ██║██║
   ██║   ██╔══██╗██╔══██║██╔══╝  ██╔══╝  ██║██║
   ██║   ██║  ██║██║  ██║██║     ██║     ██║╚██████╗
   ╚═╝   ╚═╝  ╚═╝╚═╝  ╚═╝╚═╝     ╚═╝     ╚═╝ ╚═════╝
```

[![Latest release](https://img.shields.io/github/v/release/trafficmorph-gif/tm-cli?sort=semver&label=latest)](https://github.com/trafficmorph-gif/tm-cli/releases)
[![License](https://img.shields.io/github/license/trafficmorph-gif/tm-cli)](LICENSE)

`tm` is a single static-binary CLI for the TrafficMorph `/api/v1`
API. Designed for CI integration: trigger a run, wait for the
regression verdict, and gate the build on the result.

```
tm <command> [flags]
```

## Install

### One-line install (recommended)

```bash
curl -sSL https://raw.githubusercontent.com/trafficmorph-gif/tm-cli/main/install.sh | sh
```

Detects your OS + architecture, downloads the matching binary from
GitHub Releases, verifies its SHA-256, and installs to
`~/.local/bin/tm`. Linux amd64/arm64 + macOS amd64/arm64 supported.

**Pin a version (recommended for CI):**

```bash
curl -sSL https://raw.githubusercontent.com/trafficmorph-gif/tm-cli/main/install.sh \
  | TM_VERSION=v0.7.0 sh
```

**Override the install dir** (e.g. inside Docker):

```bash
curl -sSL https://raw.githubusercontent.com/trafficmorph-gif/tm-cli/main/install.sh \
  | TM_INSTALL_DIR=/usr/local/bin sh
```

### GitHub Actions

```yaml
- uses: trafficmorph-gif/tm-cli/action@v0.7.0
  with:
    api-key: ${{ secrets.TRAFFICMORPH_API_KEY }}
    base-url: https://app.your-trafficmorph-host.com
- run: tm runs start 42 --wait --fail-on-verdict FAIL,WARN
```

See [`action/README.md`](./action/README.md) for inputs and the
composite-action design.

### Manual download

Grab the right tarball from
[the releases page](https://github.com/trafficmorph-gif/tm-cli/releases),
extract, and move `tm` somewhere on your `PATH`. Use this when you
can't run the install script (corporate proxies, etc.).

### From source

```bash
git clone https://github.com/trafficmorph-gif/tm-cli.git
cd tm-cli
make build           # → bin/tm
sudo cp bin/tm /usr/local/bin/
```

### Verify

```bash
$ tm version
tm v0.7.0 (spec v1)
```

## Prerequisites

- **A TrafficMorph API key** in the form `tm_…`. Provision one from the in-app **Settings → API keys** page.
- **A reachable TrafficMorph install.** Examples below assume `http://localhost:8092` for local development; swap for your hosted URL. There is no built-in default — the CLI requires the base URL to be set explicitly.

## Authentication

Commands that talk to the server — `tm profiles list|get`,
`tm profiles checks show|set`,
`tm runs start|stop|pause|resume`, `tm history get|requests`,
`tm metrics-export show|set|test|delete`,
`tm modules list|get|push|delete`,
`tm secrets list|set|delete` — require both
an API key and a base URL. Offline / local commands (`tm version`,
`tm help …`, `tm completion …`, any `--help` flow, plus the bare
parent groups like `tm profiles`) work without configuration, so
first-run setup like `tm completion bash >> ~/.bashrc` succeeds
before you've provisioned a key.

Set both values:

```bash
export TM_API_KEY=tm_xxxxxxxxxxxxxxxx
export TM_BASE_URL=https://app.your-trafficmorph-host.com
```

…or pass them per invocation with `--api-key` / `--base-url`.

Malformed inputs (missing scheme, wrong scheme, query strings,
fragments in the base URL; control bytes in the API key) are
rejected at startup rather than failing late on the first call.

## Common workflows

### CI gating — fail the build on a regression

```bash
tm runs start 42 --wait --fail-on-verdict FAIL,WARN
```

Starts a run for profile 42, polls until it finishes, fetches the
auto-comparison verdict, and exits with a verdict-specific code so
your CI script can branch:

| Exit code | Meaning |
|-----------|---------|
| 0 | Passed: thresholds held, and the verdict was PASS or not in `--fail-on-verdict` |
| 1 | HTTP / network / configuration error, including a server that stays unreachable while waiting; or the run lost its dispatch agents before its `--iterations` were done, or a scenario of the test lost its agents |
| 2 | FAIL — one or more checks crossed the failure threshold |
| 3 | WARN — one or more checks crossed the warn threshold |
| 4 | NO_BASELINE — no baseline run designated for the profile |
| 99 | Thresholds failed, including a run an `abortOnFail` threshold stopped early — see below |

A run that has sent everything stays `RUNNING` until its last responses are
in, about 30 s at most, so the results include them. Leave room for that in
`--wait-timeout`.

A brief error while waiting doesn't fail the step. A lost connection, a
429 (the rate limit, which all pipelines of one account share) or a 5xx
is retried, with a note on stderr, after the server's `Retry-After` or
else after a growing delay that starts at `--poll-interval`. `tm` gives
up when the server has given no usable answer for 5 minutes, or
earlier when `--wait-timeout` (30 minutes by default) is up. It then
exits 1, because the result is unknown; the run itself may still be
going. The request that starts the run is never repeated, so a step
can't start it twice.

### Short checks — a set number of requests

```bash
tm runs start 42 --wait --iterations 20 --poll-interval 1s
```

ends the run once it has done 20 iterations, or at the profile's duration if
that comes first. An iteration is one request with its redirects and
follow-ups. The limit is for this run only and overrides the profile's own
`iterations`; `--iterations 0` runs without one. The output shows how far the
run got:

```
Total reqs:   20 of 20 iterations
```

Running out of time first is not a failure by itself. Losing dispatch agents
before they were done is: the run is recorded as `ABORTED` and `tm` exits 1.
A short run also gets the verdict `NO_BASELINE`, because a comparison needs 30
seconds and 1,000 requests, so gate short checks with thresholds. `tm` refuses
the flag on a server that doesn't support it, which would run the whole
profile instead.

### Several profiles in one test

A profile whose `scenarios` list other profiles starts them all as one run:

```bash
tm runs start 42 --wait
```

`--wait` waits for the last scenario. The numbers are those of the whole test,
followed by each scenario's, and checks, thresholds and JUnit test cases on one
scenario start with its name (`scenario Search: p95 < 500ms`). A failed
threshold of any of the profiles exits 99. `--iterations` limits each scenario.

```bash
tm runs start 42 --wait --no-scenarios
```

runs profile 42 alone. Adding scenarios to a profile that a pipeline already
runs makes that pipeline send the traffic of all of them.

### CI gating — fail the build on absolute limits (thresholds)

The verdict compares a run with an earlier one. Thresholds are absolute
limits stored on the profile — "p95 under 200 ms, under 1% errors" —
and need no baseline:

```bash
curl --fail-with-body -X PUT "$TM_BASE_URL/api/v1/profiles/42/thresholds" -H "X-Api-Key: $TM_API_KEY" \
  -H 'Content-Type: application/json' -d '{
    "thresholds": [
      {"metric": "p95",       "op": "<",  "value": 200},
      {"metric": "errorRate", "op": "<=", "value": 1},
      {"metric": "avgRps",    "op": ">=", "value": 95}
    ]}'
```

That replaces only the thresholds (`[]` removes them), so you can keep
them in your repository and apply them in a step before the run. Keep
`--fail-with-body` (or `-f`): without it curl exits 0 when the server
rejects the body with a 400, and the run is then gated on whatever
thresholds the profile had before, possibly none. A body without a
`thresholds` key is rejected too, so a mistyped key can't remove them.
They can also be set in the app, in the **Alerts** tab of the profile
sidebar. Then:

```bash
tm runs start 42 --wait
```

exits **99** if any threshold failed — the same code k6 uses — and lists
which ones and by how much:

```
Thresholds:   FAIL
  FAIL  p95 < 200ms (actual 340.5ms)
  pass  errorRate <= 1% (actual 0.25%)
  pass  avgRps >= 95 rps (actual 98.3 rps)
```

No flag is needed: with `--wait`, a profile's thresholds always gate,
and they are checked before `--fail-on-verdict`. Use both to fail on an
absolute limit *or* a regression. `--no-thresholds` reports them without
failing.

| Metric | Unit | Meaning |
|---|---|---|
| `p50` `p75` `p95` `p99` | ms | Response time percentiles, as shown on the run page* |
| `errorRate` | % (0–100) | Requests with a non-2xx status or no response |
| `avgRps` `peakRps` | requests/s | Requests sent, counted when dispatched whether or not a response came back. They drop when a plan, profile or account limit throttles the run, not when the target fails, so pair them with `errorRate`. On profiles with `loadModel: USERS` they are the throughput the users achieve, so they also drop when the target slows down |
| `requests` | requests | How many there were, 0 when none: the profile's own or, with `step` or `tags`, those. Failed ones count too; add the tag `status`, e.g. `2xx`, to count only responses. `stat`: `total` (default) or `perSecond` |
| `checks` | % (0–100) | Check results that passed — see [Checks](#checks--assertions-on-every-response) |
| `blocked` `dns` `connecting` `tls` `sending` `waiting` `receiving` | ms | Time in that phase of a request, accurate to about 12%. `stat`: `p95` (default), `p50` or `p99` |
| `bytesSent` `bytesReceived` | bytes | HTTP message bytes. `stat`: `total` (default) or `perSecond` |
| `custom` | the script's | A metric the response script records with `metrics.count`, `trend`, `gauge` or `rate`, by `name` and `stat` |

Phases, bytes and custom metrics cover every request of the run, redirect
hops and follow-ups included. A `total` starts over on every pass of a looping
run:

```json
{"thresholds": [
  {"metric": "waiting",       "stat": "p99",  "op": "<",  "value": 300},
  {"metric": "bytesReceived", "stat": "total", "op": "<", "value": 5000000000, "abortOnFail": true},
  {"metric": "custom", "name": "cache_hit", "stat": "percent", "op": ">=", "value": 90}
]}
```

`tm runs start --wait` lists what the script recorded:

```
Custom metrics:
  cache_hit  rate     percent 93.4%
  orders     counter  total 1250  perSecond 20.8/s
```

A custom metric that was never recorded has no data, so its threshold
fails: have the script count 0 as well, `metrics.count('errors', bad ? 1 : 0)`.

Operators are `<`, `<=`, `>`, `>=`; up to 20 thresholds per profile. A
threshold whose metric has no data — a latency limit on a run where
nothing got a response — **fails** rather than passing on missing data. For
`requests` none is a number, 0.
A run keeps the thresholds it started with, even if they are changed
while it runs.

\*They are a sample-weighted mean of 5-second bucket percentiles, not
percentiles pooled across the whole run. On a spiky run they can read
far from the run-wide figure: a single 5-second stall moves the run-wide
p95 a lot but barely moves the mean of bucket p95s, while the mean p50
rises above the run-wide median. Requests that got no response (timeouts,
refused connections) add no latency sample at all, so a latency limit
alone won't catch them; that is what `errorRate` is for. On runs longer
than about 7 hours only the most recent ~7 hours of buckets count
towards the latency and `peakRps` figures. Thresholds use the same
numbers the run page shows, so the gate and the UI always agree.

Tag the run with the commit so a regression can be traced back to it,
and pick a dispatch region if the profile's default isn't the one you
want (`local` forces in-process dispatch):

```bash
tm runs start 42 --wait --fail-on-verdict FAIL --tag "$GITHUB_SHA" --region eu-west-1
```

`--tag` can be repeated or comma-separated (up to 20 tags); tags are
stored lowercase on the run's history row.

#### Show the result in the CI system (JUnit report)

```bash
tm runs start 42 --wait --junit reports/load-test.xml
```

writes the outcome as JUnit XML, which GitLab, Jenkins, Azure DevOps,
CircleCI and the GitHub test-report actions display. It has one test case
for the run, one per threshold (named by its condition, e.g.
`threshold: p95 < 200ms`, so it can be followed from run to run) and one
for the regression verdict, when there is one.

- The report has a failure or an error exactly when the command exits
  non-zero. It's written in that case too, so upload it even when the step
  fails.
- What doesn't gate is `skipped`, with the reason: a failed threshold under
  `--no-thresholds`, a WARN or FAIL verdict that isn't in
  `--fail-on-verdict`.
- Checks gate only through a `checks` threshold, so they aren't test cases.
  Their pass rates are in the output of the `run finished` case.
- The file is replaced before the run starts, with an error that holds until
  the run is judged. A job that is killed halfway doesn't leave an old pass.
- It names the profile, the run and its figures, but not the target URL,
  which can carry a token.

GitLab shows it in the merge request:

```yaml
load-test:
  script:
    - tm runs start 42 --wait --junit load-test.xml
  artifacts:
    when: always
    reports:
      junit: load-test.xml
```

#### Follow-up steps, single checks, and stopping a run early

A threshold can also carry:

| Field | Meaning |
|---|---|
| `step` | Measure a follow-up step of the response script instead of the profile's own request. Only for latency, `errorRate`, `requests` and `checks`. For a step, latency percentiles are taken over the whole run. With `checks`, omit it to count every check, or name a step (`primary` for the profile's own request) to count only that step's checks |
| `check` | `checks` only: measure the one check with this name |
| `tags` | Measure only the requests with all of these tags (up to 5), e.g. `{"type": "api", "status": "2xx"}`; without a `step`, follow-ups included. The profile's own request gets its tags from `httpOptions.tags`, follow-ups and custom metrics from the response script; `status` is always there. Not with `avgRps` / `peakRps`, and `status` not with `errorRate`. When nothing has the tags there is no data, and the threshold fails; for `requests` it is 0 |
| `abortOnFail` | Also evaluate the threshold while the run is live, about once a second, and stop the run as soon as it fails. Not allowed with `avgRps` / `peakRps` or the stat `perSecond`; a `total` or `max` needs `<` or `<=`, as it only rises, and a `min` `>` or `>=` |
| `delayAbortSeconds` | With `abortOnFail`: seconds into the run before it may abort, so warm-up noise doesn't stop it (0–3600, default 10) |

```json
{"thresholds": [
  {"metric": "p95",       "op": "<",  "value": 500, "step": "checkout"},
  {"metric": "errorRate", "op": "<=", "value": 5,   "abortOnFail": true, "delayAbortSeconds": 30},
  {"metric": "checks",    "op": ">=", "value": 99,  "check": "status-ok"},
  {"metric": "p99",       "op": "<",  "value": 300, "tags": {"type": "api"}}
]}
```

These aren't the tags of a run (`tm runs start --tag`), which label its row in
the history.

Besides the delay, an aborting threshold waits until its metric has at
least 50 samples (a `total` doesn't wait for them). A run it stops ends with status `COMPLETED`, but its
history row has `endReason: ABORTED` and an `abortReason`, and its
thresholds fail. `tm runs start --wait` returns as soon as the run
stops, marks the threshold that stopped it (its `actual` is the value
at that moment), and exits **99**; `--no-thresholds` reports it without
failing:

```
Aborted:      errorRate was 12.5% (limit <= 5%)
Thresholds:   FAIL
  pass  p95 of step checkout < 500ms (actual 312ms)
  FAIL  errorRate <= 5% (actual 12.5%; aborted the run)
  pass  checks of check status-ok >= 99% (actual 99.6%)
  pass  p99 tagged type=api < 300ms (actual 187ms)
Checks:
  status-ok  primary  99.6%  (2988 passed, 12 failed)
```

### Checks — assertions on every response

Checks are assertions on every response of a step, each counted as
passed or failed. They are stored on the profile:

| Type | Fields | Passes when |
|---|---|---|
| `status` | `values` | the status matches one of the codes, classes or ranges, e.g. `["200"]`, `["2xx"]`, `["301-302"]` |
| `latency` | `maxMs` | the response arrived within `maxMs` ms |
| `bodyContains` | `text` | the body contains `text` (case-sensitive) |
| `bodyNotContains` | `text` | the body doesn't contain `text` |
| `json` | `path`, optional `equals` | the body is JSON with a value at `path` (a dot path with array indexes, e.g. `data.items[0].id`), equal to `equals` when given (compared as text: `true`, `42`, `shipped`) |
| `header` | `header`, optional `equals` or `contains` | the response has the header (name case-insensitive), equal to `equals` or containing `contains` when given |

Every check has a `name` (letters, digits, `_`, `.`, `-`, up to 32
characters, unique per step) and an optional `step`: `primary`, the
profile's own request (the default), or a follow-up step name. Up to 20
per profile. A response that never came back fails every check on its
step; a request that was never sent (shed, unverified domain, chain
limit) isn't counted. Body checks read at most 1 MiB of body (64 KiB on
remote agents); a larger body fails them.

```bash
cat > checks.json <<'JSON'
[
  {"name": "status-ok", "type": "status",  "values": ["2xx"]},
  {"name": "fast",      "type": "latency", "maxMs": 800},
  {"name": "shipped",   "step": "checkout", "type": "json", "path": "order.status", "equals": "shipped"}
]
JSON

tm profiles checks set 42 --file checks.json   # replaces ALL of the profile's checks
tm profiles checks show 42                     # list them
```

```
$ tm profiles checks show 42
NAME       STEP      TYPE     CONDITION
status-ok  primary   status   2xx
fast       primary   latency  within 800 ms
shipped    checkout  json     order.status = "shipped"
```

`set` reads a JSON array of checks, or `{"checks": [...]}`, from the
file (`--file -` reads standard input) and leaves every other profile
setting alone. `[]` removes every check; a file that is empty, or an
object without a `checks` key, is refused rather than read as "no
checks". The server validates the checks and names the one it rejects
(`Check 2: unknown type 'regex'. ...`); on success `set` prints them as
saved, with defaults such as the step filled in. `show --json` prints
`{"checks": [...]}`, which `set` accepts, so
`tm profiles checks show 42 --json | tm profiles checks set 43 --file -`
copies them. A run keeps the checks it started with.

Runs report the pass/fail counts live (`GET /api/v1/profiles/{id}/status`)
and in history (`checkResults`), and `tm runs start --wait` lists them.
To gate on them, add a `checks` threshold: `{"metric": "checks", "op":
">=", "value": 99}` fails the run when fewer than 99% of all check
results passed, and `"check": "shipped"` narrows it to one check.

### List profiles

```
$ tm profiles list
ID  NAME                         CREATED
42  smoke-test-api               2026-04-12T09:14:01Z
43  load-test-checkout           2026-04-14T17:22:55Z
```

JSON for scripting:

```bash
tm profiles list --json | jq -r '.[] | "\(.id) \(.name)"'
```

### Inspect a past run

```bash
tm history get 1234 > run-1234.json
```

Returns the full metric set: response-code distribution, latency
quantiles, RPS / latency time series, secondary stats from response
scripts, the auto-comparison snapshot, and verdict reasoning.

### Download a run's requests

```bash
tm history requests 1234 --failed                      # why did some fail?
tm history requests 1234 --format csv -o requests.csv
tm history requests 1234 --failed | jq -r .error | sort | uniq -c
tm history requests 1234 --failed | jq -c 'select(.tags.type == "api")'
```

One line per request, follow-ups included: time, status, error, latency
by phase, bytes, failed checks and tags. Only runs of a profile with
`httpOptions.requestLog` keep them. A run that sent more than that many
keeps a sample with a larger share of the failed ones, so take rates and
percentiles from `tm history get`. Raise `--timeout` for a large log
over a slow connection. An interrupted download leaves no file behind.

### Run lifecycle control

```bash
tm runs start 42                      # one-shot start, don't wait
tm runs stop 42                       # idempotent — succeeds even if no run is in flight
tm runs pause 42                      # idempotent
tm runs resume 42                     # 400 if no paused run to resume
```

### Script modules

JavaScript that the init, response and cleanup scripts of all the account's
profiles can import by name, as in `import { login } from 'helpers'`. Keep the
files in your repository and push them from CI before the runs that use them:

```bash
tm modules push scripts/helpers.js scripts/urls.js   # stored as "helpers" and "urls"
cat dist/bundle.js | tm modules push - --name bundle # from standard input
tm modules list
tm modules get helpers > helpers.js
tm modules delete helpers                            # refused while something imports it
```

`push` replaces a module of the same name, and reads all the files before it
sends the first. A syntax error is refused with its line; a missing import only
when a run starts. A run in progress keeps the modules it started with.

### Secrets

Passwords, keys and tokens that the account's profiles use by name, as
`secrets.get('api-key')` in a script or `$$secret.api-key$$` in a request header or
the body:

```bash
tm secrets set api-key < key.txt                     # from standard input
tm secrets set signing-key --file private.pem
tm secrets set api-key --from-env PARTNER_API_KEY    # e.g. a masked CI variable
tm secrets list                                      # names and dates
tm secrets delete api-key                            # refused while a profile uses it
```

The value is never an argument, as arguments show in the process list and the
shell's history, and no command prints one. `set` replaces a value, leaves out
one line break at its end, and changes the runs that start after it. A value is
UTF-8 text: encode a binary key, as
`base64 < hmac.key | tr -d '\n' | tm secrets set hmac-key`, and decode it in the
script with `encoding.b64decode`.

### Metrics export

Push live run metrics to your own observability backend over
OTLP/HTTP — Prometheus 3.x with its OTLP receiver, an OpenTelemetry
Collector, or any vendor that accepts OTLP. One endpoint per account;
while export is enabled, every run pushes its metrics every interval,
plus a final export when the run ends. Available on the Team and
Business plans and on self-hosted installs.

```bash
# First save: the endpoint, plus an Authorization header whose value is
# read from $OTLP_AUTH (e.g. "Bearer <your-token>" from your CI secret store)
tm metrics-export set --endpoint https://otlp.example.com/v1/metrics \
    --header-env Authorization=OTLP_AUTH

tm metrics-export test                # send one test data point; exits 1 if it fails
tm metrics-export show                # settings (header names only) and last export status
tm metrics-export set --disable       # stop exporting, keep the settings
tm metrics-export delete              # remove endpoint and headers
```

```
$ tm metrics-export show
Endpoint:      https://otlp.example.com/v1/metrics
Headers:       Authorization
Interval:      10s
Temporality:   CUMULATIVE
Enabled:       yes
Allowed:       yes
Status:        OK
Last success:  2026-10-28T09:41:10Z
```

`set` only changes the flags you pass; everything else keeps its saved
value (`--endpoint` is required the first time):

| Flag | Meaning |
|------|---------|
| `--endpoint URL` | OTLP/HTTP metrics endpoint, including its path (usually `/v1/metrics`). Must be https on the hosted service. |
| `--interval N` | Seconds between exports while a run is live, 5-60 (default 10). |
| `--temporality cumulative\|delta` | `cumulative` (running totals; required by Prometheus) is the default. |
| `--enable` / `--disable` | Turn export on or off without losing the settings. |
| `--header-file PATH` | Headers from a file, one `Name: value` per line; blank lines and lines starting with `#` are ignored. `-` reads standard input. |
| `--header-env Name=VAR` | Header `Name` takes the value of environment variable `VAR` (its name, not `$VAR`). Repeatable; combines with `--header-file`. |
| `--clear-headers` | Remove all saved headers. |

Header values — usually your backend's API key — are never accepted
as command-line arguments, so they stay out of shell history and
process listings. They are write-only: no command or API call returns
them, and CLI errors name the header and line number, never the value.
Passing `--header-file` or `--header-env` replaces **all** saved headers
with the ones given; a header file with no headers is rejected (use
`--clear-headers` for that), and without any header flag the saved
headers are kept.

`tm metrics-export test` can take up to ~25 seconds against a slow
endpoint, so it waits 40 s unless you pass `--timeout`. The server
refuses a second test within 5 seconds.

## Configuration

| Source | Precedence |
|--------|------------|
| Command-line flags | Highest |
| Environment variables (`TM_*`) | Middle |

| Flag | Env var | Default | Notes |
|------|---------|---------|-------|
| `--api-key` | `TM_API_KEY` | _(required)_ | Full `tm_…` value. Rejected at startup if it contains control bytes (CR/LF/NUL/DEL). |
| `--base-url` | `TM_BASE_URL` | _(required)_ | URL of your TrafficMorph install. Rejected at startup if it's missing the scheme, wrong scheme, has a query string, or has a fragment. Path-prefixed deployments behind reverse proxies keep their prefix during URL resolution. |
| `--timeout` | — | `30s` | Per-HTTP-call timeout (`tm metrics-export test` waits 40s unless this is given). |
| `--json` | — | `false` | Emit machine-readable JSON. |

## License

Apache 2.0 — see [LICENSE](LICENSE).

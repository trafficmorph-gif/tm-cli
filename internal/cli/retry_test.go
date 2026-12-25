package cli

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// flakyServer serves one passing run of profile 42 and fails the requests
// that status and history name: each call to a phase takes the next fault of
// its list, and once the list is used up it answers normally.
type flakyServer struct {
	*httptest.Server
	mu      sync.Mutex
	start   []fault                // POST /start
	status  []fault                // GET the profile while waiting for the run
	history []fault                // GET the history after the start
	forever bool                   // repeat the last fault of a list instead of using it up
	calls   map[string][]time.Time // when each phase was asked
}

type fault func(w http.ResponseWriter)

func httpFault(code int, retryAfter, body string) fault {
	return func(w http.ResponseWriter) {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}
}

// dropConnection closes the connection without an answer.
func dropConnection(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

func (s *flakyServer) next(phase string, faults *[]fault) fault {
	s.calls[phase] = append(s.calls[phase], time.Now())
	if len(*faults) == 0 {
		return nil
	}
	f := (*faults)[0]
	if !s.forever || len(*faults) > 1 {
		*faults = (*faults)[1:]
	}
	return f
}

// asked returns when the CLI made each request of a phase.
func (s *flakyServer) asked(phase string) []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Time(nil), s.calls[phase]...)
}

func (s *flakyServer) run(t *testing.T) *flakyServer {
	t.Helper()
	s.calls = map[string][]time.Time{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		var f fault
		body := ""
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/profiles/42/start":
			f = s.next("start", &s.start)
			body = `{"runId": "run-7", "profileId": 42, "status": "RUNNING"}`
		case r.URL.Path == "/api/v1/profiles/42":
			f = s.next("status", &s.status)
			body = `{"id": 42, "status": "COMPLETED"}`
		case r.URL.Path == "/api/v1/history" && len(s.calls["start"]) == 0:
			body = `{"content": []}`
		case r.URL.Path == "/api/v1/history":
			f = s.next("history", &s.history)
			body = `{"content": [{"id": 7, "runId": "run-7", "profileName": "p", "autoVerdict": "PASS", "thresholdStatus": "PASS"}]}`
		default:
			f = httpFault(http.StatusNotFound, "", `{"error": "unexpected path"}`)
		}
		if f != nil {
			f(w)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(s.Close)
	return s
}

// waitForRun runs `tm runs start 42 --wait` with a report against s.
func waitForRun(t *testing.T, s *flakyServer, args ...string) (stderr string, report junitTestSuite, err error) {
	t.Helper()
	t.Setenv(EnvAPIKey, "tm_placeholder")
	t.Setenv(EnvBaseURL, s.URL)
	config = Config{}
	path := filepath.Join(t.TempDir(), "tm.xml")
	root := newRootCmd()
	root.SetArgs(append([]string{"runs", "start", "42", "--wait", "--poll-interval", "5ms", "--junit", path}, args...))
	var errOut bytes.Buffer
	root.SetOut(io.Discard)
	root.SetErr(&errOut)
	err = root.Execute()
	return errOut.String(), readReport(t, path), err
}

func setMaxPollOutage(t *testing.T, d time.Duration) {
	t.Helper()
	saved := maxPollOutage
	maxPollOutage = d
	t.Cleanup(func() { maxPollOutage = saved })
}

func TestWait_BriefErrorsDontFailThePassingRun(t *testing.T) {
	brief := []fault{
		httpFault(http.StatusBadGateway, "", "<html>Bad Gateway</html>"),
		dropConnection,
		httpFault(http.StatusServiceUnavailable, "", `{"error": "Restarting"}`),
	}
	s := (&flakyServer{status: brief, history: append([]fault(nil), brief...)}).run(t)
	stderr, report, err := waitForRun(t, s)
	if err != nil {
		t.Fatalf("err = %v, want exit 0\n%s", err, stderr)
	}
	if report.Failures+report.Errors != 0 {
		t.Errorf("report = %+v, want no failure or error", report)
	}
	if n := len(s.asked("start")); n != 1 {
		t.Errorf("the run was started %d times", n)
	}
	if a, b := len(s.asked("status")), len(s.asked("history")); a != 4 || b != 4 {
		t.Errorf("asked for the status %d times and the history %d times, want 4 and 4", a, b)
	}
	for _, want := range []string{"Could not check the run: server returned HTTP 502. Retrying in", "Could not fetch the run's result: Restarting (HTTP 503)"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr does not say %q:\n%s", want, stderr)
		}
	}
}

func TestWait_HonoursRetryAfter(t *testing.T) {
	limited := httpFault(http.StatusTooManyRequests, "1", `{"error": "Rate limit exceeded. Try again in 1 seconds."}`)
	noVerdictYet := func(w http.ResponseWriter) {
		_, _ = io.WriteString(w, `{"content": [{"id": 7, "runId": "run-7"}]}`)
	}
	s := (&flakyServer{status: []fault{limited}, history: []fault{limited, noVerdictYet}}).run(t)
	// Waiting out the limit must not use up the time allowed for the verdict:
	// without one, --fail-on-verdict fails.
	stderr, _, err := waitForRun(t, s, "--verdict-timeout", "300ms", "--fail-on-verdict", "FAIL")
	if err != nil {
		t.Fatalf("err = %v, want exit 0\n%s", err, stderr)
	}
	for _, phase := range []string{"status", "history"} {
		at := s.asked(phase)
		if len(at) < 2 {
			t.Fatalf("%s: asked %d times, want a retry", phase, len(at))
		}
		if gap := at[1].Sub(at[0]); gap < time.Second {
			t.Errorf("%s: asked again after %s, the server said to wait 1s", phase, gap)
		}
	}
}

func TestWait_GivesUpOnAServerThatStaysDown(t *testing.T) {
	down := []fault{httpFault(http.StatusServiceUnavailable, "", `{"error": "Down"}`)}
	for name, tc := range map[string]struct {
		server *flakyServer
		outage time.Duration
		args   []string
		want   string
	}{
		"while the run is going":   {&flakyServer{status: down}, 200 * time.Millisecond, nil, "lost track of the run, which may still be going: Down (HTTP 503)"},
		"within --wait-timeout":    {&flakyServer{status: down}, time.Hour, []string{"--wait-timeout", "200ms"}, "lost track of the run"},
		"when fetching the result": {&flakyServer{history: down}, 200 * time.Millisecond, nil, "history lookup failed: Down (HTTP 503)"},
		"a Retry-After too far away": {&flakyServer{status: []fault{httpFault(http.StatusServiceUnavailable, "3600", `{"error": "Maintenance"}`)}},
			time.Minute, nil, "Maintenance (HTTP 503); gave up after 1 failed attempt(s)"},
	} {
		t.Run(name, func(t *testing.T) {
			setMaxPollOutage(t, tc.outage)
			tc.server.forever = true
			s := tc.server.run(t)
			begin := time.Now()
			_, report, err := waitForRun(t, s, tc.args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if _, coded := err.(interface{ ExitCode() int }); coded {
				t.Errorf("err %v carries a gate's exit code, want the general 1", err)
			}
			if report.Errors != 1 {
				t.Errorf("report = %+v, want an error", report)
			}
			if took := time.Since(begin); took > 5*time.Second {
				t.Errorf("took %s to give up", took)
			}
			if n := len(s.asked("start")); n != 1 {
				t.Errorf("the run was started %d times", n)
			}
		})
	}
}

// Errors that repeating can't fix end the wait at once, and the request that
// starts the run is never repeated, whatever it answers.
func TestWait_WhatIsntRetried(t *testing.T) {
	refused := func(code int) []fault { return []fault{httpFault(code, "", `{"error": "No"}`)} }
	for name, tc := range map[string]struct {
		server *flakyServer
		phase  string
	}{
		"status 401":  {&flakyServer{status: refused(401)}, "status"},
		"status 403":  {&flakyServer{status: refused(403)}, "status"},
		"status 404":  {&flakyServer{status: refused(404)}, "status"},
		"history 401": {&flakyServer{history: refused(401)}, "history"},
		"start 429":   {&flakyServer{start: refused(429)}, "start"},
		"start 503":   {&flakyServer{start: refused(503)}, "start"},
		"start lost":  {&flakyServer{start: []fault{dropConnection}}, "start"},
	} {
		t.Run(name, func(t *testing.T) {
			s := tc.server.run(t)
			stderr, report, err := waitForRun(t, s)
			if err == nil || report.Errors != 1 {
				t.Fatalf("err = %v, report = %+v, want an error in both", err, report)
			}
			if n := len(s.asked(tc.phase)); n != 1 || strings.Contains(stderr, "Retrying") {
				t.Errorf("asked %d times, want once\n%s", n, stderr)
			}
		})
	}
}

// An outage is counted from its own first failure: earlier ones that passed
// don't bring the end of the wait closer.
func TestPollRetry_AnAnswerStartsTheCountAfresh(t *testing.T) {
	setMaxPollOutage(t, 300*time.Millisecond)
	blip := func(w http.ResponseWriter) { httpFault(http.StatusBadGateway, "", "")(w) }
	running := func(w http.ResponseWriter) { _, _ = io.WriteString(w, `{"id": 42, "status": "RUNNING"}`) }
	noVerdict := func(w http.ResponseWriter) {
		_, _ = io.WriteString(w, `{"content": [{"id": 7, "runId": "run-7"}]}`)
	}
	slow := func(f fault) fault {
		return func(w http.ResponseWriter) { time.Sleep(200 * time.Millisecond); f(w) }
	}
	s := (&flakyServer{
		status:  []fault{blip, slow(running), slow(running), blip},
		history: []fault{blip, noVerdict, blip},
	}).run(t)
	if stderr, _, err := waitForRun(t, s); err != nil {
		t.Fatalf("err = %v, want exit 0\n%s", err, stderr)
	}
}

func TestParseRetryAfter(t *testing.T) {
	for value, want := range map[string]time.Duration{
		"":                              0,
		"0":                             0,
		"46":                            46 * time.Second,
		"-5":                            0,
		"soon":                          0,
		"1.5":                           0,
		"9000000000000000000":           24 * time.Hour,
		"Wed, 21 Oct 2015 07:28:00 GMT": 0,
	} {
		if got := parseRetryAfter(value); got != want {
			t.Errorf("parseRetryAfter(%q) = %s, want %s", value, got, want)
		}
	}
	inAMinute := time.Now().Add(time.Minute).UTC().Format(http.TimeFormat)
	if got := parseRetryAfter(inAMinute); got < 58*time.Second || got > time.Minute {
		t.Errorf("parseRetryAfter(%q) = %s, want about a minute", inAMinute, got)
	}
}

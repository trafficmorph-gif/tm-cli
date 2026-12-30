package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// decodeHistory decodes a history row the way fetchLatestHistoryForProfile
// does — UseNumber — so numbers reach the formatter as json.Number.
func decodeHistory(t *testing.T, raw string) map[string]interface{} {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var h map[string]interface{}
	if err := dec.Decode(&h); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return h
}

const failedRow = `{
  "id": 41,
  "thresholdStatus": "FAIL",
  "thresholdResults": [
    {"metric": "p95", "op": "<", "value": 200.0, "actual": 340.5, "passed": false},
    {"metric": "errorRate", "op": "<=", "value": 1.0, "actual": 0.25, "passed": true},
    {"metric": "p99", "op": "<", "value": 500.0, "actual": null, "passed": false}
  ]
}`

func TestResolveThresholdExit_FailExits99NamingOnlyTheBrokenOnes(t *testing.T) {
	err := resolveThresholdExit(decodeHistory(t, failedRow))
	if err == nil {
		t.Fatal("expected an exit-code error for a FAIL threshold status")
	}
	ec, ok := err.(interface{ ExitCode() int })
	if !ok {
		t.Fatalf("error did not carry ExitCode(): %v", err)
	}
	if ec.ExitCode() != 99 {
		t.Errorf("got exit %d, want 99", ec.ExitCode())
	}
	msg := err.Error()
	for _, want := range []string{"p95 < 200ms (actual 340.5ms)", "p99 < 500ms (no data)"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q missing %q", msg, want)
		}
	}
	if strings.Contains(msg, "errorRate") {
		t.Errorf("message %q lists a threshold that passed", msg)
	}
}

func TestResolveThresholdExit_CaseInsensitiveAndWithoutResults(t *testing.T) {
	err := resolveThresholdExit(map[string]interface{}{"thresholdStatus": "fail"})
	ec, ok := err.(interface{ ExitCode() int })
	if !ok || ec.ExitCode() != 99 {
		t.Fatalf("lowercase fail with no results: got %v, want exit 99", err)
	}
	if err.Error() != "thresholds failed" {
		t.Errorf("got %q", err.Error())
	}
}

func TestResolveThresholdExit_PassOrNoThresholdsExitsZero(t *testing.T) {
	cases := map[string]map[string]interface{}{
		"pass":              {"thresholdStatus": "PASS"},
		"absent":            {},
		"null":              {"thresholdStatus": nil},
		"empty":             {"thresholdStatus": ""},
		"wrong type":        {"thresholdStatus": 7},
		"verdict FAIL only": {"autoVerdict": "FAIL"}, // the verdict gate's job, not this one
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			if err := resolveThresholdExit(h); err != nil {
				t.Errorf("expected nil, got %v", err)
			}
		})
	}
}

func TestPrintHistorySummary_ListsEachThreshold(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)

	printHistorySummary(cmd, decodeHistory(t, failedRow))

	out := buf.String()
	for _, want := range []string{
		"Thresholds:   FAIL",
		"  FAIL  p95 < 200ms (actual 340.5ms)",
		"  pass  errorRate <= 1% (actual 0.25%)",
		"  FAIL  p99 < 500ms (no data)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("summary missing %q:\n%s", want, out)
		}
	}
}

func TestPrintHistorySummary_OmitsThresholdsWhenNone(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)

	printHistorySummary(cmd, map[string]interface{}{"id": json.Number("1")})

	if strings.Contains(buf.String(), "Thresholds") {
		t.Errorf("summary mentions thresholds for a profile without any:\n%s", buf.String())
	}
}

func TestDescribeThreshold_PrintsPlainDecimals(t *testing.T) {
	// Jackson writes doubles in Double.toString form: 200.0, 5.0E-4.
	h := decodeHistory(t, `{"thresholdResults": [
	  {"metric": "errorRate", "op": "<=", "value": 5.0E-4, "actual": 3.0E-4, "passed": true},
	  {"metric": "peakRps", "op": ">=", "value": 1.0E7, "actual": 98.33, "passed": false}
	]}`)
	results := thresholdResults(h)
	for i, want := range []string{
		"errorRate <= 0.0005% (actual 0.0003%)",
		"peakRps >= 10000000 rps (actual 98.33 rps)",
	} {
		if got := describeThreshold(results[i]); got != want {
			t.Errorf("result %d: got %q, want %q", i, got, want)
		}
	}
}

// abortedRow is a run an abortOnFail threshold stopped: still COMPLETED on
// the profile, but the history row carries the reason and the trigger.
const abortedRow = `{
  "id": 52,
  "autoVerdict": "PASS",
  "thresholdStatus": "FAIL",
  "endReason": "ABORTED",
  "abortReason": "p95 of step checkout was 812.4 ms (limit < 500 ms)",
  "thresholdResults": [
    {"metric": "p95", "op": "<", "value": 500.0, "actual": 812.4, "passed": false,
     "step": "checkout", "triggeredAbort": true},
    {"metric": "checks", "op": ">=", "value": 99.0, "actual": 99.2, "passed": true, "check": "status-ok"},
    {"metric": "checks", "op": ">=", "value": 100.0, "actual": 97.5, "passed": false,
     "check": "shipped", "step": "checkout"}
  ],
  "checkResults": [
    {"step": "primary", "name": "status-ok", "pass": 1240, "fail": 10},
    {"step": "checkout", "name": "shipped", "pass": 390, "fail": 10},
    {"step": "primary", "name": "fast", "pass": 1250, "fail": 0}
  ]
}`

func TestDescribeThreshold_NamesCheckAndStepAndMarksTheTrigger(t *testing.T) {
	results := thresholdResults(decodeHistory(t, abortedRow))
	for i, want := range []string{
		"p95 of step checkout < 500ms (actual 812.4ms; aborted the run)",
		"checks of check status-ok >= 99% (actual 99.2%)",
		"checks of check shipped of step checkout >= 100% (actual 97.5%)",
	} {
		if got := describeThreshold(results[i]); got != want {
			t.Errorf("result %d: got %q, want %q", i, got, want)
		}
	}
}

func TestDescribeThreshold_PhasesBytesAndCustomMetrics(t *testing.T) {
	cases := map[string]string{
		`{"metric": "waiting", "stat": "p95", "op": "<", "value": 300.0, "actual": 412.5}`:                    "waiting p95 < 300ms (actual 412.5ms)",
		`{"metric": "bytesReceived", "stat": "total", "op": "<", "value": 5.0E9, "actual": 1.2E3}`:            "bytesReceived total < 5000000000 B (actual 1200 B)",
		`{"metric": "bytesSent", "stat": "perSecond", "op": "<", "value": 100, "actual": 99.5}`:               "bytesSent perSecond < 100 B/s (actual 99.5 B/s)",
		`{"metric": "requests", "stat": "total", "op": ">=", "value": 1.0E3, "actual": 0.0}`:                  "requests total >= 1000 (actual 0)",
		`{"metric": "requests", "stat": "perSecond", "op": ">=", "value": 5, "actual": 4.98, "step": "buy"}`:  "requests perSecond of step buy >= 5/s (actual 4.98/s)",
		`{"metric": "custom", "name": "orders", "stat": "total", "op": ">=", "value": 100, "actual": null}`:   "custom orders total >= 100 (no data)",
		`{"metric": "custom", "name": "orders", "stat": "perSecond", "op": ">", "value": 5, "actual": 2}`:     "custom orders perSecond > 5/s (actual 2/s)",
		`{"metric": "custom", "name": "cached", "stat": "percent", "op": ">=", "value": 99, "actual": 99.26}`: "custom cached percent >= 99% (actual 99.26%)",
		`{"metric": "custom", "name": "queue", "stat": "last", "op": ">", "value": -5, "actual": -7}`:         "custom queue last > -5 (actual -7)",
	}
	for raw, want := range cases {
		if got := describeThreshold(decodeHistory(t, raw)); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestDescribeThreshold_NamesTheTagsInOneOrder(t *testing.T) {
	cases := map[string]string{
		`{"metric": "p95", "op": "<", "value": 500, "actual": 640.5, "tags": {"type": "api", "status": "2xx", "Team": "pay"}}`: "p95 tagged Team=pay, status=2xx, type=api < 500ms (actual 640.5ms)",
		`{"metric": "checks", "op": ">=", "value": 99, "actual": null, "step": "buy", "check": "ok", "tags": {"type": "api"}}`: "checks of check ok of step buy tagged type=api >= 99% (no data)",
		`{"metric": "custom", "name": "hits", "stat": "avg", "op": "<", "value": 5, "actual": 2, "tags": {"type": "api"}}`:     "custom hits avg tagged type=api < 5 (actual 2)",
		`{"metric": "requests", "stat": "total", "op": "<", "value": 10, "actual": 2, "tags": {"status": "5xx"}}`:              "requests total tagged status=5xx < 10 (actual 2)",
		`{"metric": "p95", "op": "<", "value": 500, "actual": 1, "tags": null}`:                                                "p95 < 500ms (actual 1ms)",
	}
	for raw, want := range cases {
		for i := 0; i < 10; i++ { // a map's order changes from one range to the next
			if got := describeThreshold(decodeHistory(t, raw)); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		}
	}
}

func TestPrintHistorySummary_CustomMetrics(t *testing.T) {
	var out bytes.Buffer
	printCustomMetrics(&out, decodeHistory(t, `{"customMetrics": [
		{"name": "cached", "type": "rate", "count": 4, "values": {"percent": 75.0}},
		{"name": "orders", "type": "counter", "count": 40, "values": {"perSecond": 2.0, "total": 120.0}},
		{"name": "took", "type": "trend", "count": 9, "values": {"p95": 80.5, "avg": 12.0, "min": 1.0382068136943871E-4, "max": 1234567.8}}]}`))
	want := "Custom metrics:\n" +
		"  cached  rate     percent 75%\n" +
		"  orders  counter  total 120  perSecond 2/s\n" +
		"  took    trend    avg 12  min 0.000103821  max 1234568  p95 80.5\n"
	if got := out.String(); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	for _, none := range []string{`{}`, `{"customMetrics": null}`, `{"customMetrics": []}`} {
		out.Reset()
		if printCustomMetrics(&out, decodeHistory(t, none)); out.Len() > 0 {
			t.Errorf("%s printed %q", none, out.String())
		}
	}
}

func TestResolveThresholdExit_AbortedRunExits99NamingTheTrigger(t *testing.T) {
	err := resolveThresholdExit(decodeHistory(t, abortedRow))
	ec, ok := err.(interface{ ExitCode() int })
	if !ok || ec.ExitCode() != 99 {
		t.Fatalf("got %v, want exit 99", err)
	}
	want := "thresholds failed (an abortOnFail threshold stopped the run early): " +
		"p95 of step checkout < 500ms (actual 812.4ms; aborted the run); " +
		"checks of check shipped of step checkout >= 100% (actual 97.5%)"
	if err.Error() != want {
		t.Errorf("got  %q\nwant %q", err.Error(), want)
	}
}

func TestPrintHistorySummary_AbortAndChecks(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)

	printHistorySummary(cmd, decodeHistory(t, abortedRow))

	out := buf.String()
	for _, want := range []string{
		"Aborted:      p95 of step checkout was 812.4 ms (limit < 500 ms)\n",
		"  FAIL  p95 of step checkout < 500ms (actual 812.4ms; aborted the run)\n",
		"Checks:\n",
		"  status-ok  primary   99.2%  (1240 passed, 10 failed)\n",
		"  shipped    checkout  97.5%  (390 passed, 10 failed)\n",
		"  fast       primary   100%   (1250 passed, 0 failed)\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("summary missing %q:\n%s", want, out)
		}
	}
	// Aborted comes before the threshold list it explains.
	if strings.Index(out, "Aborted:") > strings.Index(out, "Thresholds:") {
		t.Errorf("Aborted line should precede the thresholds:\n%s", out)
	}
}

func TestPrintHistorySummary_CompletedRunWithoutChecksAddsNothing(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)

	printHistorySummary(cmd, decodeHistory(t, `{"id": 1, "endReason": "COMPLETED", "abortReason": null, "checkResults": []}`))

	if out := buf.String(); strings.Contains(out, "Aborted") || strings.Contains(out, "Checks") {
		t.Errorf("summary of a plain run mentions abort or checks:\n%s", out)
	}
}

func TestPrintHistorySummary_AbortWithoutReason(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)

	printHistorySummary(cmd, map[string]interface{}{"endReason": "ABORTED"})

	if !strings.Contains(buf.String(), "Aborted:      stopped early by an abortOnFail threshold") {
		t.Errorf("summary:\n%s", buf.String())
	}
}

func TestFormatPassRate(t *testing.T) {
	cases := []struct {
		pass, fail int64
		want       string
	}{
		{1240, 10, "99.2%"},
		{2, 1, "66.66%"},
		{99999, 1, "99.99%"}, // rounded down: a check with failures never reads 100%
		{1, 0, "100%"},
		{0, 5, "0%"},
		{0, 0, "-"},
	}
	for _, c := range cases {
		if got := formatPassRate(c.pass, c.fail); got != c.want {
			t.Errorf("formatPassRate(%d, %d) = %q, want %q", c.pass, c.fail, got, c.want)
		}
	}
}

// abortedRunServer serves a `runs start --wait` against a profile whose run
// an abortOnFail threshold stopped: no history before the start, then the
// aborted row (abortedRow, with the runId the start returned).
func abortedRunServer(t *testing.T) *httptest.Server {
	t.Helper()
	started := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/profiles/42/start":
			started = true
			_, _ = w.Write([]byte(`{"runId": "run-52", "profileId": 42, "status": "RUNNING"}`))
		case r.URL.Path == "/api/v1/profiles/42":
			_, _ = w.Write([]byte(`{"id": 42, "status": "COMPLETED"}`))
		case r.URL.Path == "/api/v1/history" && !started:
			_, _ = w.Write([]byte(`{"content": []}`))
		case r.URL.Path == "/api/v1/history":
			row := strings.Replace(abortedRow, `"id": 52,`, `"id": 52, "runId": "run-52",`, 1)
			_, _ = w.Write([]byte(`{"content": [` + row + `]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error": "unexpected ` + r.URL.Path + `"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRunsStartWait_AbortedRunExits99UnlessNoThresholds(t *testing.T) {
	out, err := runTM(t, abortedRunServer(t).URL, "", "runs", "start", "42", "--wait")
	ec, ok := err.(interface{ ExitCode() int })
	if !ok || ec.ExitCode() != 99 || !strings.Contains(err.Error(), "aborted the run") {
		t.Fatalf("err = %v, want exit 99 naming the threshold that aborted the run", err)
	}
	if !strings.Contains(out, "Aborted:      p95 of step checkout was 812.4 ms") {
		t.Errorf("output does not say the run was aborted:\n%s", out)
	}

	out, err = runTM(t, abortedRunServer(t).URL, "", "runs", "start", "42", "--wait", "--no-thresholds")
	if err != nil {
		t.Fatalf("--no-thresholds: err = %v, want exit 0", err)
	}
	if !strings.Contains(out, "Aborted:") || !strings.Contains(out, "Thresholds:   FAIL") {
		t.Errorf("--no-thresholds should still report the abort and thresholds:\n%s", out)
	}
}

func TestResolveIncompleteExit_FailsARunThatLostItsAgents(t *testing.T) {
	const lost = `"endReason": "ABORTED", "abortReason": "lost an agent in region eu-west, 6 of 9 iterations done"`
	passed := `, "thresholdResults": [{"metric": "p95", "op": "<", "value": 500, "actual": 20, "passed": true}]`
	for _, row := range []string{`{"iterations": 9, ` + lost + `}`, `{"iterations": 9, ` + lost + passed + `}`} {
		err := resolveIncompleteExit(decodeHistory(t, row))
		if err == nil || !strings.Contains(err.Error(), "6 of 9 iterations done") {
			t.Errorf("%s: got %v, want the reason", row, err)
		}
		var coded *exitCodeError
		if errors.As(err, &coded) {
			t.Errorf("%s: exits %d, want the general 1", row, coded.ExitCode())
		}
	}
	for _, row := range []string{abortedRow, `{"iterations": 9, "endReason": "COMPLETED", "totalRequests": 6}`} {
		if err := resolveIncompleteExit(decodeHistory(t, row)); err != nil {
			t.Errorf("%s: got %v, want nil", row, err)
		}
	}
}

package cli

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// readReport parses a report and checks its counts against its cases.
func readReport(t *testing.T, path string) junitTestSuite {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc junitTestSuites
	if err := xml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("not XML: %v\n%s", err, data)
	}
	if len(doc.Suites) != 1 {
		t.Fatalf("%d suites, want 1", len(doc.Suites))
	}
	s := doc.Suites[0]
	failures, errs, skipped := 0, 0, 0
	for _, c := range s.Cases {
		if c.Failure != nil {
			failures++
		}
		if c.Error != nil {
			errs++
		}
		if c.Skipped != nil {
			skipped++
		}
	}
	if s.Tests != len(s.Cases) || s.Failures != failures || s.Errors != errs || s.Skipped != skipped ||
		doc.Tests != s.Tests || doc.Failures != failures || doc.Errors != errs || doc.Skipped != skipped {
		t.Errorf("counts don't match the cases:\n%s", data)
	}
	return s
}

func caseNamed(t *testing.T, s junitTestSuite, name string) junitTestCase {
	t.Helper()
	for _, c := range s.Cases {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no case %q in %+v", name, s.Cases)
	return junitTestCase{}
}

// The report and the exit code must never disagree, whatever the row and flags.
func TestJUnit_HasAProblemExactlyWhenTheCommandFails(t *testing.T) {
	rows := map[string]string{
		"nothing gates":           `{"id": 1}`,
		"thresholds pass":         `{"thresholdStatus": "PASS", "thresholdResults": [{"metric": "p95", "op": "<", "value": 200, "actual": 90, "passed": true}]}`,
		"thresholds fail":         failedRow,
		"fail without results":    `{"thresholdStatus": "FAIL"}`,
		"aborted":                 abortedRow,
		"verdict pass":            `{"autoVerdict": "PASS"}`,
		"verdict warn":            `{"autoVerdict": "WARN", "autoVerdictReasons": "p95 +12%"}`,
		"verdict fail":            `{"autoVerdict": "FAIL", "thresholdStatus": "PASS"}`,
		"no baseline":             `{"autoVerdict": "NO_BASELINE"}`,
		"verdict and limits fail": `{"autoVerdict": "FAIL", "thresholdStatus": "FAIL"}`,
	}
	for name, raw := range rows {
		for _, noThresholds := range []bool{false, true} {
			for _, failOn := range []string{"", "FAIL", "FAIL,WARN", "NO_BASELINE"} {
				history := decodeHistory(t, raw)
				var outcome error
				if !noThresholds {
					outcome = resolveThresholdExit(history)
				}
				if outcome == nil {
					outcome = resolveGateExit(history, failOn)
				}
				r := &junitReport{profile: "42", noThresholds: noThresholds, failOnVerdict: failOn, history: history}
				doc := r.build(outcome)
				if problem := doc.Failures+doc.Errors > 0; problem != (outcome != nil) {
					t.Errorf("%s, no-thresholds=%v, fail-on=%q: report has a problem: %v, command error: %v\n%+v",
						name, noThresholds, failOn, problem, outcome, doc.Suites[0].Cases)
				}
			}
		}
	}
}

func TestJUnit_AbortedRunNamesEachThresholdAndWhatItMeasured(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reports", "load", "tm.xml") // the folders don't exist yet
	_, err := runTM(t, abortedRunServer(t).URL, "", "runs", "start", "42", "--wait", "--junit", path)
	if ec, ok := err.(interface{ ExitCode() int }); !ok || ec.ExitCode() != 99 {
		t.Fatalf("err = %v, want exit 99 as without --junit", err)
	}

	s := readReport(t, path)
	if s.Name != "profile 42" || s.Failures != 2 || s.Errors != 0 {
		t.Errorf("suite = %+v", s)
	}
	trigger := caseNamed(t, s, "threshold: p95 of step checkout < 500ms")
	if trigger.Failure == nil || trigger.Failure.Message != "actual 812.4ms; aborted the run" {
		t.Errorf("trigger = %+v", trigger.Failure)
	}
	if c := caseNamed(t, s, "threshold: checks of check status-ok >= 99%"); c.Failure != nil || c.Skipped != nil {
		t.Errorf("a threshold that held isn't a plain pass: %+v", c)
	}
	run := caseNamed(t, s, "run finished")
	if run.Failure != nil || run.Error != nil || !strings.Contains(run.SystemOut, "status-ok  primary   99.2%") {
		t.Errorf("run case = %+v, want a pass with the check counts in its output", run)
	}
	if c := caseNamed(t, s, "regression verdict"); c.Failure != nil || c.Skipped != nil {
		t.Errorf("PASS verdict = %+v", c)
	}
}

func TestJUnit_WhatIsntEnforcedIsSkippedNotFailed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tm.xml")
	if _, err := runTM(t, abortedRunServer(t).URL, "", "runs", "start", "42", "--wait", "--no-thresholds", "--junit", path); err != nil {
		t.Fatalf("err = %v, want exit 0", err)
	}
	s := readReport(t, path)
	c := caseNamed(t, s, "threshold: p95 of step checkout < 500ms")
	if s.Failures != 0 || c.Skipped == nil || !strings.Contains(c.Skipped.Message, "actual 812.4ms") ||
		!strings.Contains(c.Skipped.Message, "--no-thresholds") {
		t.Errorf("case = %+v", c)
	}
}

func TestJUnit_RunDetails(t *testing.T) {
	r := &junitReport{profile: "42", failOnVerdict: "FAIL", history: decodeHistory(t, `{
	  "id": 9007199254740993, "runId": "run-7", "profileName": "Checkout <EU> & \"UK\"",
	  "targetUrl": "https://api.example.com/?token=placeholder",
	  "startedAt": "2026-10-01T14:00:00.250+02:00", "finishedAt": "2026-10-01T12:01:30.750Z", "durationSeconds": 600,
	  "autoVerdict": "WARN", "autoVerdictReasons": "p95 +12%\u0007", "avgRps": 98.0}`)}
	r.path = filepath.Join(t.TempDir(), "tm.xml")
	if err := r.write(nil); err != nil {
		t.Fatal(err)
	}
	s := readReport(t, r.path)
	if s.Name != `Checkout <EU> & "UK"` || s.Cases[0].ClassName != s.Name {
		t.Errorf("name = %q, class = %q", s.Name, s.Cases[0].ClassName)
	}
	if s.Time != "90.5" || s.Timestamp != "2026-10-01T12:00:00" {
		t.Errorf("time = %q, timestamp = %q", s.Time, s.Timestamp)
	}
	props := map[string]string{}
	for _, p := range s.Properties.Properties {
		props[p.Name] = p.Value
	}
	if props["runId"] != "run-7" || props["historyId"] != "9007199254740993" || props["avgRps"] != "98" {
		t.Errorf("properties = %v", props)
	}
	if c := caseNamed(t, s, "regression verdict"); c.Skipped == nil || !strings.Contains(c.Skipped.Message, "verdict WARN: p95 +12%") {
		t.Errorf("verdict case = %+v", c)
	}
	if data, _ := os.ReadFile(r.path); strings.Contains(string(data), "placeholder") {
		t.Errorf("the target URL, which can carry a token, is in the report:\n%s", data)
	}
}

func TestJUnit_AFailureBeforeTheRowReplacesAnOldReport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error": "Monthly quota reached"}`))
			return
		}
		_, _ = w.Write([]byte(`{"content": []}`))
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "tm.xml")
	if err := os.WriteFile(path, []byte(`<testsuites tests="1"/>`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := runTM(t, srv.URL, "", "runs", "start", "42", "--wait", "--junit", path)
	if err == nil {
		t.Fatal("want an error")
	}
	s := readReport(t, path)
	if c := caseNamed(t, s, "run finished"); c.Error == nil || !strings.Contains(c.Error.Message, "Monthly quota reached") {
		t.Errorf("case = %+v", c)
	}
}

func TestJUnit_StartLeavesAReportThatIsntAPass(t *testing.T) {
	r := &junitReport{profile: "42", path: filepath.Join(t.TempDir(), "tm.xml")}
	if err := r.start(); err != nil {
		t.Fatal(err)
	}
	if s := readReport(t, r.path); s.Errors != 1 {
		t.Errorf("suite = %+v, want an error until the run is judged", s)
	}
}

func TestJUnit_BadUsageStopsBeforeTheRunStarts(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusTeapot)
	}))
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for want, args := range map[string][]string{
		"--junit requires --wait":    {"--junit", "tm.xml"},
		"--junit needs a file path":  {"--wait", "--junit", ""},
		`needs a file path, got "-"`: {"--wait", "--junit", "-"},
		"--junit: ":                  {"--wait", "--junit", filepath.Join(file, "tm.xml")},
	} {
		_, err := runTM(t, srv.URL, "", append([]string{"runs", "start", "42"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: err = %v, want %q", args, err, want)
		}
	}
	if calls != 0 {
		t.Errorf("%d requests went out before the usage error", calls)
	}
}

func TestJUnit_AReportThatCantBeWrittenFailsAPassingRunAndKeepsAGatesCode(t *testing.T) {
	r := &junitReport{profile: "42", path: t.TempDir()} // a folder
	if err := r.finish(nil); err == nil || !strings.Contains(err.Error(), "--junit") {
		t.Errorf("passing run: err = %v", err)
	}
	err := r.finish(&exitCodeError{code: 99, msg: "thresholds failed"})
	if ec, ok := err.(interface{ ExitCode() int }); !ok || ec.ExitCode() != 99 || !strings.Contains(err.Error(), "wasn't written") {
		t.Errorf("gated run: err = %v, want exit 99 mentioning the report", err)
	}
}

package cli

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The JUnit XML report of `tm runs start --wait --junit <file>`. Its test
// cases are exactly what decides the exit code — the run finishing, each
// threshold, the regression verdict — so a CI system that reads the report
// and one that reads the exit code agree: the report has a failure or an
// error if and only if the command exits non-zero. What was measured but
// doesn't gate (a failed threshold with --no-thresholds, a verdict that
// isn't in --fail-on-verdict) is a skipped case saying so, and check counts,
// which gate only through a threshold, are in the output of the run's case.

type junitTestSuites struct {
	XMLName  xml.Name         `xml:"testsuites"`
	Name     string           `xml:"name,attr"`
	Tests    int              `xml:"tests,attr"`
	Failures int              `xml:"failures,attr"`
	Errors   int              `xml:"errors,attr"`
	Skipped  int              `xml:"skipped,attr"`
	Time     string           `xml:"time,attr"`
	Suites   []junitTestSuite `xml:"testsuite"`
}

type junitTestSuite struct {
	Name       string           `xml:"name,attr"`
	Tests      int              `xml:"tests,attr"`
	Failures   int              `xml:"failures,attr"`
	Errors     int              `xml:"errors,attr"`
	Skipped    int              `xml:"skipped,attr"`
	Time       string           `xml:"time,attr"`
	Timestamp  string           `xml:"timestamp,attr,omitempty"`
	Properties *junitProperties `xml:"properties,omitempty"`
	Cases      []junitTestCase  `xml:"testcase"`
}

type junitProperties struct {
	Properties []junitProperty `xml:"property"`
}

type junitProperty struct {
	Name  string `xml:"name,attr"`
	Value string `xml:"value,attr"`
}

type junitTestCase struct {
	ClassName string        `xml:"classname,attr"`
	Name      string        `xml:"name,attr"`
	Time      string        `xml:"time,attr"`
	Failure   *junitProblem `xml:"failure,omitempty"`
	Error     *junitProblem `xml:"error,omitempty"`
	Skipped   *junitSkipped `xml:"skipped,omitempty"`
	SystemOut string        `xml:"system-out,omitempty"`
}

type junitProblem struct {
	Message string `xml:"message,attr"`
	Type    string `xml:"type,attr"`
	Text    string `xml:",chardata"`
}

type junitSkipped struct {
	Message string `xml:"message,attr"`
}

const (
	junitRunCase     = "run finished"
	junitVerdictCase = "regression verdict"
)

// junitReport writes one command's report to path.
type junitReport struct {
	path          string
	profile       string // as given on the command line, until the row names it
	noThresholds  bool
	failOnVerdict string
	history       map[string]interface{} // the run's row; nil until it's found
}

// start checks that the report can be written before a run spends quota, and
// leaves one that says the run was never judged. It replaces a report from an
// earlier run, and stays if this process is killed, so a CI system can't take
// either for a pass.
func (r *junitReport) start() error {
	if err := os.MkdirAll(filepath.Dir(r.path), 0o755); err != nil {
		return fmt.Errorf("--junit: %w", err)
	}
	if err := r.write(fmt.Errorf("tm stopped before the run was judged")); err != nil {
		return fmt.Errorf("--junit: %w", err)
	}
	return nil
}

// finish writes the report for the command's outcome and returns the error
// to exit with: the outcome's own, or the write's if the run itself passed.
func (r *junitReport) finish(outcome error) error {
	if err := r.write(outcome); err != nil {
		if outcome != nil {
			return outcomeWithNote(outcome, fmt.Sprintf("the --junit report wasn't written: %v", err))
		}
		return fmt.Errorf("--junit: %w", err)
	}
	return outcome
}

// outcomeWithNote adds a note to an error's message and keeps its exit code.
func outcomeWithNote(outcome error, note string) error {
	msg := outcome.Error() + "; " + note
	if coded, ok := outcome.(interface{ ExitCode() int }); ok {
		return &exitCodeError{code: coded.ExitCode(), msg: msg}
	}
	return fmt.Errorf("%s", msg)
}

func (r *junitReport) write(outcome error) error {
	data, err := xml.MarshalIndent(r.build(outcome), "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(r.path, append([]byte(xml.Header), append(data, '\n')...), 0o644)
}

// build turns the run's row and the command's outcome into the report.
func (r *junitReport) build(outcome error) junitTestSuites {
	suite := junitTestSuite{Name: "profile " + r.profile, Time: "0"}
	if r.history == nil {
		message := "the run wasn't judged"
		if outcome != nil {
			message = outcome.Error()
		}
		suite.Cases = []junitTestCase{{Name: junitRunCase, Time: "0",
			Error: &junitProblem{Message: message, Type: "run", Text: message}}}
	} else {
		if name, _ := r.history["profileName"].(string); strings.TrimSpace(name) != "" {
			suite.Name = name
		}
		suite.Time, suite.Timestamp = junitTimes(r.history)
		suite.Properties = junitRunProperties(r.history)
		var summary bytes.Buffer
		writeHistorySummary(&summary, r.history)
		suite.Cases = append(suite.Cases, junitTestCase{Name: junitRunCase, Time: suite.Time, SystemOut: summary.String()})
		suite.Cases = append(suite.Cases, r.thresholdCases()...)
		suite.Cases = append(suite.Cases, r.verdictCases()...)
	}
	if outcome != nil && !anyProblem(suite.Cases) {
		// The run passed its gates but the command failed, e.g. writing its output.
		suite.Cases[0].Error = &junitProblem{Message: outcome.Error(), Type: "run", Text: outcome.Error()}
	}
	for i := range suite.Cases {
		c := &suite.Cases[i]
		c.ClassName = suite.Name
		if c.Time == "" {
			c.Time = "0"
		}
		suite.Tests++
		switch {
		case c.Error != nil:
			suite.Errors++
		case c.Failure != nil:
			suite.Failures++
		case c.Skipped != nil:
			suite.Skipped++
		}
	}
	return junitTestSuites{Name: "TrafficMorph", Tests: suite.Tests, Failures: suite.Failures, Errors: suite.Errors,
		Skipped: suite.Skipped, Time: suite.Time, Suites: []junitTestSuite{suite}}
}

func anyProblem(cases []junitTestCase) bool {
	for _, c := range cases {
		if c.Error != nil || c.Failure != nil {
			return true
		}
	}
	return false
}

// thresholdCases has one case per threshold, named by its condition only, so
// a CI system can follow the same case from run to run.
func (r *junitReport) thresholdCases() []junitTestCase {
	enforced := !r.noThresholds && resolveThresholdExit(r.history) != nil
	problem := func(message, text string) junitTestCase {
		if !enforced {
			return junitTestCase{Skipped: &junitSkipped{Message: message + "; not enforced (--no-thresholds)"}}
		}
		return junitTestCase{Failure: &junitProblem{Message: message, Type: "threshold", Text: text}}
	}
	var cases []junitTestCase
	failed := false
	for _, result := range thresholdResults(r.history) {
		c := junitTestCase{}
		if passed, _ := result["passed"].(bool); !passed {
			failed = true
			c = problem(thresholdActual(result), describeThreshold(result))
		}
		c.Name = "threshold: " + thresholdCondition(result)
		cases = append(cases, c)
	}
	// The status is what the exit code follows, so a FAIL always shows.
	if status, _ := r.history["thresholdStatus"].(string); strings.EqualFold(status, "FAIL") && !failed {
		c := problem("thresholds failed", "thresholds failed")
		c.Name = "thresholds"
		cases = append(cases, c)
	}
	return cases
}

// verdictCases has one case when the run was compared with a baseline or
// --fail-on-verdict asks for it, and none otherwise.
func (r *junitReport) verdictCases() []junitTestCase {
	verdict := pickVerdict(r.history)
	gate := resolveGateExit(r.history, r.failOnVerdict)
	if verdict == "" && gate == nil {
		return nil
	}
	message := "verdict " + verdict
	if reasons, _ := r.history["autoVerdictReasons"].(string); reasons != "" {
		message += ": " + reasons
	}
	c := junitTestCase{Name: junitVerdictCase}
	switch {
	case verdict == "":
		c.Error = &junitProblem{Message: gate.Error(), Type: "verdict", Text: gate.Error()}
	case gate != nil:
		c.Failure = &junitProblem{Message: message, Type: "verdict", Text: message}
	case !strings.EqualFold(verdict, "PASS"):
		c.Skipped = &junitSkipped{Message: message + "; not in --fail-on-verdict"}
	}
	return []junitTestCase{c}
}

// junitTimes returns the run's length in seconds and its start, in the
// zoneless UTC form the JUnit schema has. Unknown is "0" and "".
func junitTimes(history map[string]interface{}) (string, string) {
	startedAt, _ := history["startedAt"].(string)
	finishedAt, _ := history["finishedAt"].(string)
	started, startErr := time.Parse(time.RFC3339, startedAt)
	finished, finishErr := time.Parse(time.RFC3339, finishedAt)
	length := "0"
	if startErr == nil && finishErr == nil && finished.After(started) {
		length = strconv.FormatFloat(finished.Sub(started).Seconds(), 'f', -1, 64)
	} else if seconds := countValue(history["durationSeconds"]); seconds > 0 {
		length = strconv.FormatInt(seconds, 10)
	}
	if startErr != nil {
		return length, ""
	}
	return length, started.UTC().Format("2006-01-02T15:04:05")
}

// junitRunProperties identifies the run and its headline figures. The target
// URL is left out: reports are kept and shown more widely than a CI log, and
// a URL can carry a token.
func junitRunProperties(history map[string]interface{}) *junitProperties {
	var out []junitProperty
	for _, key := range []string{"id", "runId", "profileId", "region", "endReason", "thresholdStatus", "autoVerdict",
		"totalRequests", "iterations", "totalErrors", "avgRps", "peakRps"} {
		value, ok := history[key]
		if !ok || value == nil || value == "" {
			continue
		}
		if key == "id" {
			key = "historyId"
		}
		text := formatThresholdNumber(value)
		if n, ok := value.(json.Number); ok {
			if _, err := n.Int64(); err == nil {
				text = n.String() // an id as it is, not through a float
			}
		}
		out = append(out, junitProperty{Name: key, Value: text})
	}
	if len(out) == 0 {
		return nil
	}
	return &junitProperties{Properties: out}
}

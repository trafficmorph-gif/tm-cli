package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/trafficmorph-gif/tm-cli/internal/api"
)

func TestParseVerdictList(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"FAIL", []string{"FAIL"}},
		{"fail,warn", []string{"FAIL", "WARN"}},
		{"FAIL, WARN , NO_BASELINE", []string{"FAIL", "WARN", "NO_BASELINE"}},
		{"   ", nil},
		{",,FAIL,,", []string{"FAIL"}},
	}
	for _, c := range cases {
		got := parseVerdictList(c.in)
		if !stringSliceEq(got, c.want) {
			t.Errorf("parseVerdictList(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestExitCodeForVerdict(t *testing.T) {
	cases := map[string]int{
		"FAIL":        2,
		"fail":        2,
		"WARN":        3,
		"NO_BASELINE": 4,
		"PASS":        1, // PASS shouldn't trigger gating, but if it does we use the catch-all
		"":            1,
		"garbage":     1,
	}
	for v, want := range cases {
		if got := exitCodeForVerdict(v); got != want {
			t.Errorf("exitCodeForVerdict(%q) = %d, want %d", v, got, want)
		}
	}
}

func TestPickVerdict(t *testing.T) {
	cases := []struct {
		name string
		in   map[string]interface{}
		want string
	}{
		{"present", map[string]interface{}{"autoVerdict": "FAIL"}, "FAIL"},
		{"absent", map[string]interface{}{}, ""},
		{"wrong type", map[string]interface{}{"autoVerdict": 42}, ""},
		{"null", map[string]interface{}{"autoVerdict": nil}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := pickVerdict(c.in); got != c.want {
				t.Errorf("pickVerdict(%v) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func stringSliceEq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestResolveGateExit_NoGate locks in that --fail-on-verdict
// being unset disables the CI gate entirely — runs without
// regression checks must produce exit 0 even on FAIL verdicts.
func TestResolveGateExit_NoGate(t *testing.T) {
	cases := []map[string]interface{}{
		{"autoVerdict": "PASS"},
		{"autoVerdict": "FAIL"},
		{"autoVerdict": "WARN"},
		{"autoVerdict": "NO_BASELINE"},
		{}, // missing verdict
	}
	for _, h := range cases {
		if err := resolveGateExit(h, ""); err != nil {
			t.Errorf("expected nil with no gate for %v, got: %v", h, err)
		}
	}
}

// TestResolveGateExit_MatchingVerdict — the happy gating path:
// matched verdict produces the verdict-specific exit code.
func TestResolveGateExit_MatchingVerdict(t *testing.T) {
	cases := []struct {
		verdict      string
		gate         string
		wantExitCode int
	}{
		{"FAIL", "FAIL", 2},
		{"WARN", "WARN", 3},
		{"NO_BASELINE", "NO_BASELINE", 4},
		{"FAIL", "FAIL,WARN", 2},
		{"WARN", "FAIL,WARN", 3},
		{"FAIL", "fail", 2}, // gate normalization is case-insensitive
	}
	for _, c := range cases {
		t.Run(c.verdict+"_in_"+c.gate, func(t *testing.T) {
			err := resolveGateExit(map[string]interface{}{"autoVerdict": c.verdict}, c.gate)
			if err == nil {
				t.Fatalf("expected exit-code error for verdict=%q gate=%q", c.verdict, c.gate)
			}
			ec, ok := err.(interface{ ExitCode() int })
			if !ok {
				t.Fatalf("error did not carry ExitCode(): %v", err)
			}
			if ec.ExitCode() != c.wantExitCode {
				t.Errorf("verdict=%q gate=%q: got exit %d, want %d",
					c.verdict, c.gate, ec.ExitCode(), c.wantExitCode)
			}
		})
	}
}

// TestResolveGateExit_NonMatchingVerdict — a verdict NOT in the
// gate list passes (exit 0). The CI use case: `--fail-on-verdict FAIL`
// should NOT fail on PASS or WARN, only on FAIL.
func TestResolveGateExit_NonMatchingVerdict(t *testing.T) {
	cases := []struct {
		verdict string
		gate    string
	}{
		{"PASS", "FAIL"},
		{"PASS", "FAIL,WARN"},
		{"WARN", "FAIL"},
		{"NO_BASELINE", "FAIL"},
	}
	for _, c := range cases {
		t.Run(c.verdict+"_not_in_"+c.gate, func(t *testing.T) {
			err := resolveGateExit(map[string]interface{}{"autoVerdict": c.verdict}, c.gate)
			if err != nil {
				t.Errorf("verdict=%q gate=%q: expected nil, got: %v", c.verdict, c.gate, err)
			}
		})
	}
}

// TestResolveGateExit_FailsClosedOnMissingVerdict pins the P1 fix:
// when --fail-on-verdict is set but the history row has no
// autoVerdict (either because the auto-compare worker hasn't run
// yet, or because the profile has no baseline), the gate must fail
// CLOSED with a non-zero exit. The previous implementation returned
// nil here, producing a silent false-pass — exactly the regression
// shape --fail-on-verdict exists to catch.
func TestResolveGateExit_FailsClosedOnMissingVerdict(t *testing.T) {
	cases := []struct {
		name    string
		history map[string]interface{}
	}{
		{"empty map", map[string]interface{}{}},
		{"verdict is null", map[string]interface{}{"autoVerdict": nil}},
		{"verdict is empty string", map[string]interface{}{"autoVerdict": ""}},
		{"verdict is wrong type", map[string]interface{}{"autoVerdict": 42}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := resolveGateExit(c.history, "FAIL,WARN")
			if err == nil {
				t.Fatal("expected non-nil error — gate must fail closed on missing verdict")
			}
			ec, ok := err.(interface{ ExitCode() int })
			if !ok {
				t.Fatalf("expected exit-code error, got: %T %v", err, err)
			}
			if ec.ExitCode() == 0 {
				t.Errorf("expected non-zero exit code, got 0 (= false-pass)")
			}
		})
	}
}

// TestPickID covers every JSON-decode shape an id field might take.
// json.Unmarshal into map[string]interface{} produces float64 for
// numbers by default; json.Number is the alternative path a caller
// gets when using a Decoder with UseNumber(). Test-constructed
// rows often use raw int64 or int.
func TestPickID(t *testing.T) {
	int64Ptr := func(v int64) *int64 { return &v }
	cases := []struct {
		name string
		in   map[string]interface{}
		want *int64
	}{
		{"float64 (default json.Unmarshal path)", map[string]interface{}{"id": float64(42)}, int64Ptr(42)},
		{"json.Number small (production decoder uses UseNumber)", map[string]interface{}{"id": json.Number("42")}, int64Ptr(42)},
		{"json.Number large (beyond float64 mantissa)", map[string]interface{}{"id": json.Number("9007199254740993")}, int64Ptr(9007199254740993)},
		{"json.Number invalid → nil", map[string]interface{}{"id": json.Number("not a number")}, nil},
		{"int64 (test fixture path)", map[string]interface{}{"id": int64(42)}, int64Ptr(42)},
		{"int", map[string]interface{}{"id": 42}, int64Ptr(42)},
		{"missing field", map[string]interface{}{}, nil},
		{"null", map[string]interface{}{"id": nil}, nil},
		{"wrong type — string", map[string]interface{}{"id": "42"}, nil},
		{"wrong type — bool", map[string]interface{}{"id": true}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := pickID(c.in)
			switch {
			case got == nil && c.want == nil:
				return
			case got == nil || c.want == nil:
				t.Fatalf("got %v, want %v", got, c.want)
			case *got != *c.want:
				t.Errorf("got %d, want %d", *got, *c.want)
			}
		})
	}
}

// TestClassifyHistoryAttempt locks in the P1 stale-run fix: the
// retry loop's per-iteration decision must distinguish
// "previous run's row" from "our run's row" and from
// "row not yet inserted." Each outcome drives a different control-
// flow path in waitForHistoryWithVerdict, so getting any branch
// wrong would either fail-fast on a transient state or hang
// waiting for a row that's already there.
func TestClassifyHistoryAttempt(t *testing.T) {
	int64Ptr := func(v int64) *int64 { return &v }
	cases := []struct {
		name        string
		row         map[string]interface{}
		priorTopID  *int64
		wantOutcome historyAttemptOutcome
	}{
		{
			name:        "nil row → wait for row",
			row:         nil,
			priorTopID:  int64Ptr(100),
			wantOutcome: outcomeWaitRow,
		},
		{
			name:        "row id == priorTopID → wait for new row (the bug this fix exists for)",
			row:         map[string]interface{}{"id": int64(100), "autoVerdict": "PASS"},
			priorTopID:  int64Ptr(100),
			wantOutcome: outcomeWaitRow,
		},
		{
			name:        "row id == priorTopID with verdict — STILL wait for row",
			row:         map[string]interface{}{"id": int64(100), "autoVerdict": "FAIL"},
			priorTopID:  int64Ptr(100),
			wantOutcome: outcomeWaitRow,
		},
		{
			name:        "new row but no verdict → wait for verdict",
			row:         map[string]interface{}{"id": int64(101), "autoVerdict": ""},
			priorTopID:  int64Ptr(100),
			wantOutcome: outcomeWaitVerdict,
		},
		{
			name:        "new row, verdict missing field → wait for verdict",
			row:         map[string]interface{}{"id": int64(101)},
			priorTopID:  int64Ptr(100),
			wantOutcome: outcomeWaitVerdict,
		},
		{
			name:        "new row with verdict → done",
			row:         map[string]interface{}{"id": int64(101), "autoVerdict": "PASS"},
			priorTopID:  int64Ptr(100),
			wantOutcome: outcomeDone,
		},
		{
			name:        "no prior history + any row with verdict → done",
			row:         map[string]interface{}{"id": int64(1), "autoVerdict": "PASS"},
			priorTopID:  nil,
			wantOutcome: outcomeDone,
		},
		{
			name:        "no prior history + row without verdict → wait for verdict",
			row:         map[string]interface{}{"id": int64(1)},
			priorTopID:  nil,
			wantOutcome: outcomeWaitVerdict,
		},
		// Fail-closed branches when we have a priorTopID but can't
		// extract a row id to compare against. Without these, a
		// server-side shape change (renamed field, type drift) or
		// a malformed response could route a stale row's
		// verdict straight into the CI gate.
		{
			name:        "priorTopID set + row missing id field → wait for row (fail closed)",
			row:         map[string]interface{}{"autoVerdict": "PASS"},
			priorTopID:  int64Ptr(100),
			wantOutcome: outcomeWaitRow,
		},
		{
			name:        "priorTopID set + row id wrong type → wait for row (fail closed)",
			row:         map[string]interface{}{"id": "not a number", "autoVerdict": "FAIL"},
			priorTopID:  int64Ptr(100),
			wantOutcome: outcomeWaitRow,
		},
		{
			name:        "priorTopID set + row id null → wait for row (fail closed)",
			row:         map[string]interface{}{"id": nil, "autoVerdict": "PASS"},
			priorTopID:  int64Ptr(100),
			wantOutcome: outcomeWaitRow,
		},
		// Symmetric: WITHOUT a priorTopID there's no stale-row
		// vector, so an unparseable id falls through to the verdict
		// check (no fail-closed needed — there's no anchor to fail
		// against).
		{
			name:        "no priorTopID + row missing id field → done (no anchor to fail against)",
			row:         map[string]interface{}{"autoVerdict": "PASS"},
			priorTopID:  nil,
			wantOutcome: outcomeDone,
		},
		// json.Number path (the UseNumber decoder produces this).
		// Verifies the classifier correctly threads large / lossless
		// ids through pickID's json.Number branch.
		{
			name:        "priorTopID set + row id is json.Number matching priorTopID → wait for row",
			row:         map[string]interface{}{"id": json.Number("100"), "autoVerdict": "PASS"},
			priorTopID:  int64Ptr(100),
			wantOutcome: outcomeWaitRow,
		},
		{
			name:        "priorTopID set + row id is json.Number differing → done",
			row:         map[string]interface{}{"id": json.Number("101"), "autoVerdict": "PASS"},
			priorTopID:  int64Ptr(100),
			wantOutcome: outcomeDone,
		},
		// Beyond-float64 precision: ids >= 2^53 round to even
		// nearest float64. Verify json.Number preserves them.
		{
			name:        "priorTopID set + row id is large json.Number matching priorTopID → wait for row",
			row:         map[string]interface{}{"id": json.Number("9007199254740993"), "autoVerdict": "FAIL"},
			priorTopID:  int64Ptr(9007199254740993),
			wantOutcome: outcomeWaitRow,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := classifyHistoryAttempt(c.row, c.priorTopID)
			if got != c.wantOutcome {
				t.Errorf("got outcome %d, want %d", got, c.wantOutcome)
			}
		})
	}
}

// TestValidateVerdictList covers the up-front --fail-on-verdict
// guard. The CI false-pass shape this prevents:
//
//	tm runs start 1 --wait --fail-on-verdict FAILL  ← typo
//
// parseVerdictList alone would accept that, run the load test,
// and report "verdict didn't match anything in the gate set" →
// exit 0 → broken CI thinks the build is green. The validator
// catches typos before any HTTP work begins.
func TestValidateVerdictList(t *testing.T) {
	t.Run("accepts canonical tokens", func(t *testing.T) {
		// Every token the server can emit as autoVerdict, minus
		// PASS (deliberately rejected — gating on PASS is almost
		// certainly a typo). Single + comma-combinations.
		cases := []string{
			"FAIL",
			"WARN",
			"NO_BASELINE",
			"FAIL,WARN",
			"FAIL,WARN,NO_BASELINE",
			"NO_BASELINE,FAIL",
		}
		for _, spec := range cases {
			t.Run(spec, func(t *testing.T) {
				if err := validateVerdictList(parseVerdictList(spec)); err != nil {
					t.Errorf("expected %q to validate, got: %v", spec, err)
				}
			})
		}
	})
	t.Run("rejects unknown tokens", func(t *testing.T) {
		// Typos + invented values. Each case must produce a non-
		// nil error AND mention the offending token in the message
		// so the user can self-correct without re-reading docs.
		cases := []struct {
			spec      string
			mustMatch string
		}{
			{"FAILL", "FAILL"},
			{"fail,WARM", "WARM"},
			{"WARN,FOOO", "FOOO"},
			{"PASS", "PASS"}, // PASS is intentionally rejected
			{"PASS,FAIL", "PASS"},
		}
		for _, c := range cases {
			t.Run(c.spec, func(t *testing.T) {
				err := validateVerdictList(parseVerdictList(c.spec))
				if err == nil {
					t.Fatalf("expected error for %q", c.spec)
				}
				if !strings.Contains(err.Error(), c.mustMatch) {
					t.Errorf("error %q must mention %q", err.Error(), c.mustMatch)
				}
				// The error must also list the valid set so the
				// user knows the allowed values.
				for _, valid := range []string{"FAIL", "WARN", "NO_BASELINE"} {
					if !strings.Contains(err.Error(), valid) {
						t.Errorf("error %q must list valid token %q", err.Error(), valid)
					}
				}
			})
		}
	})
	t.Run("empty list is fine — used when --fail-on-verdict is unset", func(t *testing.T) {
		if err := validateVerdictList(parseVerdictList("")); err != nil {
			t.Errorf("expected empty list to validate, got: %v", err)
		}
	})
}

// TestResolveFailOnVerdictSpec_RejectsDelimiterOnlyInputs pins the
// false-pass fix: a user typing `--fail-on-verdict ","` or
// `--fail-on-verdict "   "` clearly INTENDED to set a gate but
// produced an empty token list after parsing. Without this guard,
// validateVerdictList would treat the empty list as "no unknown
// tokens" (vacuously valid) and resolveGateExit would iterate zero
// tokens — exiting 0 even on FAIL verdicts. The CI gate would be
// silently disabled and the user wouldn't know until a regression
// shipped.
func TestResolveFailOnVerdictSpec_RejectsDelimiterOnlyInputs(t *testing.T) {
	cases := []string{
		",",
		",,,",
		"   ",
		" , , , ",
		",  ,",
		"\t",
		"\n",
	}
	for _, spec := range cases {
		t.Run("spec="+spec, func(t *testing.T) {
			_, err := resolveFailOnVerdictSpec(spec)
			if err == nil {
				t.Fatalf("expected error for delimiter-only spec %q — gate would otherwise be silently disabled", spec)
			}
			// Error must surface the user's actual input so they
			// can see what got rejected. And it must list the
			// valid set so the user can fix it.
			if !strings.Contains(err.Error(), spec) {
				// Whitespace specs render oddly; check via "no usable tokens" instead.
				if !strings.Contains(err.Error(), "no usable tokens") {
					t.Errorf("error %q should reference the empty-parse outcome", err.Error())
				}
			}
			for _, valid := range []string{"FAIL", "WARN", "NO_BASELINE"} {
				if !strings.Contains(err.Error(), valid) {
					t.Errorf("error %q should list valid token %q", err.Error(), valid)
				}
			}
		})
	}
}

// TestResolveFailOnVerdictSpec_HappyPath confirms the full
// pipeline accepts well-formed specs and returns the canonical
// list. This is the regression guard against over-tightening:
// the empty-list rejection above must NOT break valid specs.
func TestResolveFailOnVerdictSpec_HappyPath(t *testing.T) {
	cases := []struct {
		spec string
		want []string
	}{
		{"FAIL", []string{"FAIL"}},
		{"fail", []string{"FAIL"}},
		{"FAIL,WARN", []string{"FAIL", "WARN"}},
		{"  FAIL  ,  WARN  ", []string{"FAIL", "WARN"}},
		{"FAIL,,WARN", []string{"FAIL", "WARN"}}, // single empty token in the middle is OK
		{"FAIL,WARN,NO_BASELINE", []string{"FAIL", "WARN", "NO_BASELINE"}},
	}
	for _, c := range cases {
		t.Run(c.spec, func(t *testing.T) {
			got, err := resolveFailOnVerdictSpec(c.spec)
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", c.spec, err)
			}
			if !stringSliceEq(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

// TestResolveFailOnVerdictSpec_ForwardsUnknownTokenErrors confirms
// that resolveFailOnVerdictSpec still surfaces the unknown-token
// error from validateVerdictList — the empty-list check above must
// not shadow the more-specific validation below it.
func TestResolveFailOnVerdictSpec_ForwardsUnknownTokenErrors(t *testing.T) {
	_, err := resolveFailOnVerdictSpec("FAILL")
	if err == nil {
		t.Fatal("expected unknown-token error for FAILL")
	}
	if !strings.Contains(err.Error(), "FAILL") {
		t.Errorf("error should name the offending token; got: %v", err)
	}
	if !strings.Contains(err.Error(), "unknown") {
		t.Errorf("error should classify itself as unknown-token; got: %v", err)
	}
}

// TestWrapControlCall_DecodeFailureOnSuccessStatus pins the P2 fix:
// a 2xx response with malformed JSON must surface as an error, not
// be silently swallowed (which would print empty fields and exit
// 0, masking server contract drift).
func TestWrapControlCall_DecodeFailureOnSuccessStatus(t *testing.T) {
	// Faked "endpoint call" — returns whatever status + body we want.
	wrapped := wrapControlCall("stop", func(_ context.Context, _ *api.ClientWithResponses, _ int64) (int, []byte, error) {
		return 200, []byte("not valid json"), nil
	})
	_, _, _, err := wrapped(context.Background(), nil, 0)
	if err == nil {
		t.Fatal("expected decode error to be returned on 2xx with malformed body")
	}
	if !strings.Contains(err.Error(), "decode stop response") {
		t.Errorf("error should name the verb being decoded; got: %v", err)
	}
	if !strings.Contains(err.Error(), "200") {
		t.Errorf("error should carry the HTTP status for debugging; got: %v", err)
	}
}

// TestWrapControlCall_4xxBypassesDecode confirms that error
// responses are NOT decoded as TrafficRunControlResponse — the
// body shape is the {"error":"..."} envelope on those branches,
// and trying to fit it into the control DTO would emit a
// misleading "decode failed" noise. The 4xx path must return
// (nil, status, body, nil) so the caller formats the real error.
func TestWrapControlCall_4xxBypassesDecode(t *testing.T) {
	wrapped := wrapControlCall("pause", func(_ context.Context, _ *api.ClientWithResponses, _ int64) (int, []byte, error) {
		return 400, []byte(`{"error":"Profile not found"}`), nil
	})
	parsed, status, body, err := wrapped(context.Background(), nil, 0)
	if err != nil {
		t.Fatalf("4xx path must NOT return decode error, got: %v", err)
	}
	if parsed != nil {
		t.Errorf("4xx path must return nil parsed; the caller formats from body")
	}
	if status != 400 {
		t.Errorf("expected status 400, got %d", status)
	}
	if string(body) != `{"error":"Profile not found"}` {
		t.Errorf("body must be returned unchanged for the caller's error formatter; got %q", body)
	}
}

// TestWrapControlCall_HappyPath confirms valid 2xx JSON decodes
// into the typed struct.
func TestWrapControlCall_HappyPath(t *testing.T) {
	wrapped := wrapControlCall("resume", func(_ context.Context, _ *api.ClientWithResponses, _ int64) (int, []byte, error) {
		return 200, []byte(`{"profileId":42,"runId":"abc","status":"PAUSED"}`), nil
	})
	parsed, status, _, err := wrapped(context.Background(), nil, 0)
	if err != nil {
		t.Fatalf("happy path produced unexpected error: %v", err)
	}
	if status != 200 {
		t.Errorf("expected status 200, got %d", status)
	}
	if parsed == nil {
		t.Fatal("expected non-nil parsed body on 2xx")
	}
	if parsed.Status == nil || *parsed.Status != "PAUSED" {
		t.Errorf("status field not decoded correctly: %+v", parsed.Status)
	}
}

// TestErrHistoryRowNotReady_IsSentinel — the sentinel error is
// what the retry loop in waitForHistoryWithVerdict keys off to
// decide "retry" vs "fail fast". Locking the identity in keeps
// future refactors of fetchLatestHistoryForProfile from accidentally
// downgrading the sentinel to a generic error message (which the
// retry loop would then treat as a real failure and exit early)
// or upgrading some real failure to use the sentinel (which would
// mask 401/403/500 behind a misleading timeout).
func TestErrHistoryRowNotReady_IsSentinel(t *testing.T) {
	if !errors.Is(errHistoryRowNotReady, errHistoryRowNotReady) {
		t.Fatal("errors.Is should match the sentinel against itself")
	}
	wrapped := errors.New("wrapping: " + errHistoryRowNotReady.Error())
	if errors.Is(wrapped, errHistoryRowNotReady) {
		t.Fatal("a string-equal but unrelated error must NOT match the sentinel — " +
			"retry-vs-fail-fast classification depends on identity equality")
	}
}

func TestStartRun_PlainStartUsesStartEndpoint(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"runId":"r1","status":"RUNNING","profileId":42}`))
	}))
	defer srv.Close()
	c, err := api.NewClientWithResponses(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	status, body, err := startRun(context.Background(), c, 42, "", nil, nil, false)
	if err != nil || status != 200 {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if gotPath != "/api/v1/profiles/42/start" {
		t.Fatalf("path = %q; plain starts must keep using /start for older servers", gotPath)
	}
	if !strings.Contains(string(body), `"r1"`) {
		t.Fatalf("body = %s", body)
	}
}

func TestStartRun_RegionAndTagsUseRunsEndpoint(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"runId":"r2","status":"RUNNING","profileId":42}`))
	}))
	defer srv.Close()
	c, err := api.NewClientWithResponses(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := startRun(context.Background(), c, 42, "eu-west-1", []string{"abc123", "release-7"}, nil, false); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/v1/profiles/42/runs" {
		t.Fatalf("path = %q, want /api/v1/profiles/42/runs", gotPath)
	}
	if gotBody["region"] != "eu-west-1" {
		t.Fatalf("region = %v", gotBody["region"])
	}
	tags, _ := gotBody["tags"].([]any)
	if len(tags) != 2 || tags[0] != "abc123" || tags[1] != "release-7" {
		t.Fatalf("tags = %v", gotBody["tags"])
	}
}

func TestStartRun_TagsOnlyOmitsRegion(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c, _ := api.NewClientWithResponses(srv.URL)

	if _, _, err := startRun(context.Background(), c, 42, "", []string{"abc123"}, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, present := gotBody["region"]; present {
		t.Fatalf("region must be omitted so the server applies the profile default; body = %v", gotBody)
	}
}

func TestRunsStart_Iterations(t *testing.T) {
	profile := `{"id":42,"iterations":0}`
	var started []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(profile))
			return
		}
		body, _ := io.ReadAll(r.Body)
		started = append(started, r.URL.Path+" "+strings.TrimSpace(string(body)))
		_, _ = w.Write([]byte(`{"runId":"r1","status":"RUNNING","profileId":42}`))
	}))
	defer srv.Close()
	previous, previousFlags := config, runsStart
	defer func() { config, runsStart = previous, previousFlags }()
	config.BaseURL, config.APIKey = srv.URL, "test-key"
	start := func(args ...string) error {
		cmd := newRunsStartCmd()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(append([]string{"42"}, args...))
		return cmd.Execute()
	}

	for _, value := range []string{"20", "0"} {
		if err := start("--iterations", value); err != nil {
			t.Fatal(err)
		}
	}
	if err := start(); err != nil {
		t.Fatal(err)
	}
	want := []string{`/api/v1/profiles/42/runs {"iterations":20}`, `/api/v1/profiles/42/runs {"iterations":0}`,
		`/api/v1/profiles/42/start `}
	if !reflect.DeepEqual(started, want) {
		t.Fatalf("started %q, want %q", started, want)
	}

	if err := start("--iterations", "-1"); err == nil || !strings.Contains(err.Error(), "--iterations must be") {
		t.Fatalf("a negative limit: err = %v", err)
	}
	profile = `{"id":42}` // an older server would ignore the limit and run the whole profile
	if err := start("--iterations", "20"); err == nil || !strings.Contains(err.Error(), "doesn't support --iterations") {
		t.Fatalf("an older server: err = %v", err)
	}
	if len(started) != len(want) {
		t.Fatalf("a refused start still started a run: %q", started)
	}
}

func TestRunsStart_NoScenariosRunsTheProfileAlone(t *testing.T) {
	var started []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		started = append(started, r.URL.Path+" "+strings.TrimSpace(string(body)))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"runId":"r1","status":"RUNNING","profileId":42}`))
	}))
	defer srv.Close()
	for _, args := range [][]string{{"--no-scenarios"}, {"--no-scenarios", "--region", "local"}, {}} {
		if _, err := runTM(t, srv.URL, "", append([]string{"runs", "start", "42"}, args...)...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	want := []string{`/api/v1/profiles/42/runs {"scenarios":[]}`,
		`/api/v1/profiles/42/runs {"region":"local","scenarios":[]}`, `/api/v1/profiles/42/start `}
	if !reflect.DeepEqual(started, want) {
		t.Fatalf("started %q, want %q", started, want)
	}
}

// scenariosRow is a test of two scenarios: the second one's threshold failed,
// and both have a check named status-ok.
const scenariosRow = `{"id": 7, "profileName": "Buy", "totalRequests": 1560, "totalErrors": 3, "thresholdStatus": "FAIL",
	"scenarios": [
		{"name": "Buy", "startDelaySeconds": 0, "totalRequests": 60, "totalErrors": 0, "avgRps": 1.0, "latencyQuantiles": {"p95": 80.5}, "thresholdStatus": "PASS"},
		{"name": "Search", "startDelaySeconds": 30, "totalRequests": 1500, "totalErrors": 3, "avgRps": 50.0, "latencyQuantiles": {"p95": 340.0}, "thresholdStatus": "FAIL"},
		{"name": "Browse", "startDelaySeconds": 0, "totalRequests": 0, "totalErrors": 0, "latencyQuantiles": {}}],
	"thresholdResults": [
		{"metric": "p95", "op": "<", "value": 200.0, "actual": 80.5, "passed": true, "scenario": "Buy"},
		{"metric": "p95", "op": "<", "value": 200.0, "actual": 340.0, "passed": false, "scenario": "Search"},
		{"metric": "p95", "op": "<", "value": 500.0, "actual": 335.0, "passed": true}],
	"checkResults": [
		{"step": "primary", "name": "status-ok", "pass": 60, "fail": 0, "scenario": "Buy"},
		{"step": "primary", "name": "status-ok", "pass": 1497, "fail": 3, "scenario": "Search"}],
	"customMetrics": [{"name": "orders", "type": "counter", "count": 4, "values": {"total": 4}, "scenario": "Buy"}]}`

func TestScenariosAreListedAndNamedInTheResults(t *testing.T) {
	var out strings.Builder
	writeHistorySummary(&out, decodeHistory(t, scenariosRow))
	for _, want := range []string{
		"Scenarios:\n  Buy     from 0s   60 requests    0 errors  1 RPS   p95 80.5ms  thresholds PASS\n" +
			"  Search  from 30s  1500 requests  3 errors  50 RPS  p95 340ms   thresholds FAIL\n" +
			"  Browse  from 0s   0 requests     0 errors  -       no latency\n",
		"  FAIL  scenario Search: p95 < 200ms (actual 340ms)\n",
		"  pass  p95 < 500ms (actual 335ms)\n",
		"  scenario Search: status-ok  primary  99.8%  (1497 passed, 3 failed)\n",
		"  scenario Buy: orders  counter  total 4\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}

	err := resolveThresholdExit(decodeHistory(t, scenariosRow))
	if err == nil || !strings.Contains(err.Error(), "thresholds failed: scenario Search: p95 < 200ms") {
		t.Errorf("the exit message doesn't name the scenario: %v", err)
	}

	report := (&junitReport{history: decodeHistory(t, scenariosRow)}).build(err)
	var names []string
	for _, c := range report.Suites[0].Cases {
		names = append(names, c.Name)
	}
	want := []string{"run finished", "threshold: scenario Buy: p95 < 200ms",
		"threshold: scenario Search: p95 < 200ms", "threshold: p95 < 500ms"}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("test cases %q, want %q", names, want)
	}
}

// Only one scenario has an iteration limit, so the test's own row has none.
func TestResolveIncompleteExit_FailsATestWhoseScenarioLostItsAgents(t *testing.T) {
	const aborted = `"endReason": "ABORTED", "abortReason": "scenario Browse: lost an agent in region eu-west, 6 of 9 iterations done"`
	err := resolveIncompleteExit(decodeHistory(t, `{"scenarios": [{"name": "Buy"}, {"name": "Browse"}], `+aborted+`}`))
	if err == nil || !strings.Contains(err.Error(), "scenario Browse: lost an agent") {
		t.Errorf("got %v, want the reason", err)
	}
	failed := `, "thresholdResults": [{"metric": "p95", "op": "<", "value": 5, "actual": 20, "passed": false, "scenario": "Buy"}]`
	if err := resolveIncompleteExit(decodeHistory(t, `{"scenarios": [{"name": "Buy"}], `+aborted+failed+`}`)); err != nil {
		t.Errorf("a failed threshold says more, got %v", err)
	}
}

func TestIterationsNote(t *testing.T) {
	for _, tc := range []struct {
		total, limit interface{}
		want         string
	}{
		{json.Number("20"), json.Number("20"), " of 20 iterations"},
		{json.Number("7"), json.Number("20"), " of 20 iterations (the run ended first)"},
		{json.Number("7"), nil, ""},
	} {
		if got := iterationsNote(map[string]interface{}{"totalRequests": tc.total, "iterations": tc.limit}); got != tc.want {
			t.Errorf("iterationsNote(%v of %v) = %q, want %q", tc.total, tc.limit, got, tc.want)
		}
	}
}

// TestSelectHistoryRow covers the identity race: a concurrent start of the
// same profile replaces our in-flight run (which then writes no history
// row), so the newest row can be another run's. The gates must only ever
// judge the row whose runId /start returned.
func TestSelectHistoryRow(t *testing.T) {
	prior := int64(10)
	row := func(id int64, runID string) map[string]interface{} {
		r := map[string]interface{}{"id": json.Number(strconv.FormatInt(id, 10)), "autoVerdict": "PASS"}
		if runID != "" {
			r["runId"] = runID
		}
		return r
	}
	cases := []struct {
		name       string
		rows       []map[string]interface{}
		started    string
		wantID     int64 // 0 = nil row
		wantOthers []string
	}{
		{"ours on top", []map[string]interface{}{row(12, "mine"), row(10, "old")}, "mine", 12, nil},
		{"ours behind another run's row", []map[string]interface{}{row(13, "theirs"), row(12, "mine"), row(10, "old")}, "mine", 12, []string{"theirs"}},
		{"only another run's row: not ours", []map[string]interface{}{row(12, "theirs"), row(10, "old")}, "mine", 0, []string{"theirs"}},
		{"ours not landed yet", []map[string]interface{}{row(10, "old")}, "mine", 0, nil},
		{"legacy rows without runId fall back to the newest row", []map[string]interface{}{row(12, ""), row(10, "")}, "mine", 12, nil},
		{"no runId from /start falls back to the newest row", []map[string]interface{}{row(12, "theirs"), row(10, "old")}, "", 12, nil},
		{"empty page", nil, "mine", 0, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, others := selectHistoryRow(c.rows, &prior, c.started)
			switch {
			case c.wantID == 0 && got != nil:
				t.Errorf("got row %v, want none", got["id"])
			case c.wantID != 0 && (got == nil || *pickID(got) != c.wantID):
				t.Errorf("got row %v, want id %d", got, c.wantID)
			}
			if strings.Join(others, ",") != strings.Join(c.wantOthers, ",") {
				t.Errorf("got others %v, want %v", others, c.wantOthers)
			}
		})
	}
}

// TestWaitForHistory_RefusesAnotherRunsRow drives the wait loop against a
// server whose only new row belongs to a different run: it must fail
// (exit 1) naming both runs, not return that row to the gates.
func TestWaitForHistory_RefusesAnotherRunsRow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content": [
		  {"id": 12, "runId": "theirs", "autoVerdict": "PASS", "thresholdStatus": "PASS"},
		  {"id": 10, "runId": "old", "autoVerdict": "FAIL"}
		]}`))
	}))
	defer srv.Close()
	c, err := api.NewClientWithResponses(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	savedVerdictTimeout, savedTimeout := runsStart.verdictTimeout, config.Timeout
	runsStart.verdictTimeout, config.Timeout = time.Millisecond, 10*time.Second
	defer func() { runsStart.verdictTimeout, config.Timeout = savedVerdictTimeout, savedTimeout }()

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetErr(io.Discard)
	prior := int64(10)

	row, err := waitForHistoryWithVerdict(cmd, c, 42, &prior, "mine")
	if err == nil {
		t.Fatalf("expected an error, got row %v", row)
	}
	for _, want := range []string{"mine", "theirs"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}

	row, err = waitForHistoryWithVerdict(cmd, c, 42, &prior, "theirs")
	if err != nil || pickRunID(row) != "theirs" {
		t.Fatalf("matching runId: got row %v, err %v", row, err)
	}
}

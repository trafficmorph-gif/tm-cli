package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeSecret stands in for a backend API key; no error may contain it.
const fakeSecret = "placeholder-secret-value"

func TestParseHeaderFile(t *testing.T) {
	in := "\uFEFF# OTLP backend headers\r\n" +
		"\r\n" +
		"Authorization: Bearer <your-token>\r\n" +
		"   # indented comment\n" +
		"X-Scope-OrgID:tenant-1\n" +
		"  X-Basic :  user:pass  \n"
	got, err := parseHeaderFile(strings.NewReader(in), "test")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"Authorization": "Bearer <your-token>",
		"X-Scope-OrgID": "tenant-1",
		"X-Basic":       "user:pass", // only the first colon separates name and value
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestParseHeaderFile_EmptyFileYieldsNoHeaders(t *testing.T) {
	got, err := parseHeaderFile(strings.NewReader("# nothing here\n\n"), "test")
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, err %v; want an empty map", got, err)
	}
}

func TestParseHeaderFile_ErrorsNameTheLineButNeverTheValue(t *testing.T) {
	cases := []struct {
		name  string
		in    string
		want  []string
		avoid []string
	}{
		{"missing colon", "# c\nAuthorization Bearer " + fakeSecret + "\n",
			[]string{"line 2", `"Name: value"`}, nil},
		{"invalid name", "Bearer " + fakeSecret + ": x\n",
			[]string{"line 1", "invalid header name"}, nil},
		{"missing name", ": " + fakeSecret + "\n",
			[]string{"line 1", "missing header name"}, nil},
		{"empty value", "\nAuthorization:   \n",
			[]string{"line 2", `"Authorization" has no value`}, nil},
		{"duplicate, case-insensitive", "Authorization: a\nauthorization: " + fakeSecret + "\n",
			[]string{"line 2", `"Authorization" is listed twice`}, nil},
		{"control byte", "Authorization: Bearer\x01" + fakeSecret + "\n",
			[]string{"line 1", `"Authorization"`, "0x01"}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := parseHeaderFile(strings.NewReader(c.in), "--header-file h.txt")
			if err == nil {
				t.Fatal("expected an error")
			}
			msg := err.Error()
			if !strings.HasPrefix(msg, "--header-file h.txt ") {
				t.Errorf("error %q should name the source", msg)
			}
			for _, w := range c.want {
				if !strings.Contains(msg, w) {
					t.Errorf("error %q should contain %q", msg, w)
				}
			}
			if strings.Contains(msg, fakeSecret) || strings.Contains(msg, "Bearer") {
				t.Errorf("error %q echoes the header value", msg)
			}
		})
	}
}

func TestParseHeaderEnv(t *testing.T) {
	env := map[string]string{"OTLP_AUTH": "  Bearer <your-token>\n", "ORG": "tenant-1"}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }

	got, err := parseHeaderEnv([]string{"Authorization=OTLP_AUTH", "X-Scope-OrgID=ORG"}, lookup)
	if err != nil {
		t.Fatal(err)
	}
	if got["Authorization"] != "Bearer <your-token>" || got["X-Scope-OrgID"] != "tenant-1" || len(got) != 2 {
		t.Fatalf("got %v", got)
	}
}

func TestParseHeaderEnv_Errors(t *testing.T) {
	env := map[string]string{"EMPTY": "   ", "SECRET": fakeSecret, "BAD": "a\x7fb"}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	cases := []struct {
		name string
		spec []string
		want []string
	}{
		{"no equals sign", []string{fakeSecret}, []string{"#1", "Name=ENV_VAR"}},
		{"invalid header name", []string{"X-Ok=SECRET", "Bad Name=SECRET"}, []string{"#2", "invalid header name"}},
		{"shell-expanded value instead of a name", []string{"Authorization=Bearer " + fakeSecret},
			[]string{"Authorization", "not $OTLP_AUTH"}},
		{"unset variable", []string{"Authorization=" + strings.ToUpper("placeholderNotSet")},
			[]string{"Authorization", "not set or empty"}},
		{"empty variable", []string{"Authorization=EMPTY"}, []string{"Authorization", "not set or empty"}},
		{"control byte in value", []string{"Authorization=BAD"}, []string{"Authorization", "DEL"}},
		{"duplicate header", []string{"Authorization=SECRET", "AUTHORIZATION=SECRET"}, []string{"listed twice"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := parseHeaderEnv(c.spec, lookup)
			if err == nil {
				t.Fatal("expected an error")
			}
			msg := err.Error()
			for _, w := range c.want {
				if !strings.Contains(msg, w) {
					t.Errorf("error %q should contain %q", msg, w)
				}
			}
			if strings.Contains(msg, fakeSecret) || strings.Contains(msg, "PLACEHOLDERNOTSET") {
				t.Errorf("error %q echoes the right-hand side of --header-env", msg)
			}
		})
	}
}

// metricsExportServer records the requests a command makes.
type metricsExportServer struct {
	*httptest.Server
	method, path string
	body         map[string]any
	hits         int
}

func newMetricsExportServer(t *testing.T, status int, response string) *metricsExportServer {
	t.Helper()
	s := &metricsExportServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits++
		s.method, s.path = r.Method, r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		s.body = nil
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &s.body); err != nil {
				t.Errorf("request body is not JSON: %v", err)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(response))
	}))
	t.Cleanup(s.Close)
	return s
}

// runTM runs the root command against baseURL with a placeholder key.
func runTM(t *testing.T, baseURL, stdin string, args ...string) (string, error) {
	t.Helper()
	t.Setenv(EnvAPIKey, "tm_placeholder")
	t.Setenv(EnvBaseURL, baseURL)
	config = Config{}
	root := newRootCmd()
	root.SetArgs(args)
	var stdout bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(io.Discard)
	root.SetIn(strings.NewReader(stdin))
	err := root.Execute()
	return stdout.String(), err
}

const savedConfigJSON = `{"configured":true,"allowed":true,"endpoint":"https://otlp.example.com/v1/metrics",
  "headerNames":["Authorization"],"intervalSeconds":15,"temporality":"DELTA","enabled":false,
  "status":{"state":"FAILING","detail":"HTTP 401","lastSuccessAt":"2026-10-01T12:00:00Z"}}`

func TestMetricsExportSet_RejectsInvalidFlagsBeforeCallingTheServer(t *testing.T) {
	srv := newMetricsExportServer(t, 200, savedConfigJSON)
	headerFile := filepath.Join(t.TempDir(), "headers.txt")
	if err := os.WriteFile(headerFile, []byte("Authorization: Bearer <your-token>\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	emptyHeaderFile := filepath.Join(t.TempDir(), "empty.txt")
	if err := os.WriteFile(emptyHeaderFile, []byte("# secret not rendered\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"no flags", nil, "nothing to change"},
		{"enable and disable", []string{"--enable", "--disable"}, "enable"},
		{"clear-headers with header-file", []string{"--clear-headers", "--header-file", headerFile}, "clear-headers"},
		{"clear-headers with header-env", []string{"--clear-headers", "--header-env", "A=B"}, "clear-headers"},
		{"unknown temporality", []string{"--temporality", "gauge"}, "cumulative or delta"},
		{"empty endpoint", []string{"--endpoint", " "}, "--endpoint must not be empty"},
		{"non-numeric interval", []string{"--interval", "10s"}, "interval"},
		{"missing header file", []string{"--header-file", filepath.Join(t.TempDir(), "nope")}, "--header-file"},
		{"unset header env", []string{"--header-env", "Authorization=TM_TEST_PLACEHOLDER_UNSET"}, "not set or empty"},
		{"header value on the command line", []string{"--header", "Authorization: x"}, "unknown flag"},
		{"header file without headers", []string{"--header-file", emptyHeaderFile}, "--clear-headers"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := runTM(t, srv.URL, "", append([]string{"metrics-export", "set"}, c.args...)...)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got error %v, want one containing %q", err, c.want)
			}
		})
	}
	if srv.hits != 0 {
		t.Fatalf("invalid flags reached the server %d times", srv.hits)
	}
}

func TestMetricsExportSet_RequestBody(t *testing.T) {
	headerFile := filepath.Join(t.TempDir(), "headers.txt")
	if err := os.WriteFile(headerFile, []byte("# backend\nAuthorization: Bearer <your-token>\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TM_TEST_ORG_ID", "tenant-1")
	cases := []struct {
		name  string
		args  []string
		stdin string
		want  string // JSON of the expected body
	}{
		{"settings only keep the saved headers",
			[]string{"--endpoint", "https://otlp.example.com/v1/metrics", "--interval", "15", "--temporality", "Delta", "--disable"}, "",
			`{"endpoint":"https://otlp.example.com/v1/metrics","intervalSeconds":15,"temporality":"DELTA","enabled":false}`},
		{"enable", []string{"--enable"}, "", `{"enabled":true}`},
		{"clear headers sends an empty map", []string{"--clear-headers"}, "", `{"headers":{}}`},
		{"file and env headers are merged",
			[]string{"--header-file", headerFile, "--header-env", "X-Scope-OrgID=TM_TEST_ORG_ID"}, "",
			`{"headers":{"Authorization":"Bearer <your-token>","X-Scope-OrgID":"tenant-1"}}`},
		{"header file from stdin", []string{"--header-file", "-"}, "Authorization: Bearer <your-token>\n",
			`{"headers":{"Authorization":"Bearer <your-token>"}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := newMetricsExportServer(t, 200, savedConfigJSON)
			out, err := runTM(t, srv.URL, c.stdin, append([]string{"metrics-export", "set"}, c.args...)...)
			if err != nil {
				t.Fatal(err)
			}
			if srv.method != http.MethodPut || srv.path != "/api/v1/account/metrics-export" {
				t.Fatalf("request = %s %s", srv.method, srv.path)
			}
			var want map[string]any
			if err := json.Unmarshal([]byte(c.want), &want); err != nil {
				t.Fatal(err)
			}
			gotJSON, _ := json.Marshal(srv.body)
			wantJSON, _ := json.Marshal(want)
			if string(gotJSON) != string(wantJSON) {
				t.Fatalf("body = %s, want %s", gotJSON, wantJSON)
			}
			if !strings.Contains(out, "saved") || strings.Contains(out, "<your-token>") {
				t.Fatalf("output %q should confirm the save and never print header values", out)
			}
		})
	}
}

func TestMetricsExportShow(t *testing.T) {
	srv := newMetricsExportServer(t, 200, savedConfigJSON)
	out, err := runTM(t, srv.URL, "", "metrics-export", "show")
	if err != nil {
		t.Fatal(err)
	}
	if srv.method != http.MethodGet || srv.path != "/api/v1/account/metrics-export" {
		t.Fatalf("request = %s %s", srv.method, srv.path)
	}
	for _, want := range []string{
		"https://otlp.example.com/v1/metrics", "Authorization", "15s", "DELTA",
		"Enabled:", "no", "Allowed:", "FAILING (HTTP 401)", "2026-10-01T12:00:00Z",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestMetricsExportShow_NotConfigured(t *testing.T) {
	srv := newMetricsExportServer(t, 200, `{"configured":false,"allowed":false,"status":null}`)
	out, err := runTM(t, srv.URL, "", "metrics-export", "show")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Configured:  no") || !strings.Contains(out, "plan doesn't include") {
		t.Fatalf("output:\n%s", out)
	}
}

func TestMetricsExportTest(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := newMetricsExportServer(t, 200, `{"success":true,"error":null}`)
		out, err := runTM(t, srv.URL, "", "metrics-export", "test")
		if err != nil {
			t.Fatal(err)
		}
		if srv.method != http.MethodPost || srv.path != "/api/v1/account/metrics-export/test" {
			t.Fatalf("request = %s %s", srv.method, srv.path)
		}
		if !strings.Contains(out, "accepted") {
			t.Fatalf("output %q", out)
		}
	})
	t.Run("failure exits non-zero, also with --json", func(t *testing.T) {
		srv := newMetricsExportServer(t, 200, `{"success":false,"error":"HTTP 401"}`)
		out, err := runTM(t, srv.URL, "", "metrics-export", "test", "--json")
		ec, ok := err.(interface{ ExitCode() int })
		if !ok || ec.ExitCode() != 1 || !strings.Contains(err.Error(), "HTTP 401") {
			t.Fatalf("err = %v, want an exit-code-1 error naming the failure", err)
		}
		if !strings.Contains(out, `"success": false`) {
			t.Fatalf("--json output %q", out)
		}
	})
	t.Run("rate limited", func(t *testing.T) {
		srv := newMetricsExportServer(t, 429, `{"error":"Wait a few seconds before testing again"}`)
		_, err := runTM(t, srv.URL, "", "metrics-export", "test")
		if err == nil || !strings.Contains(err.Error(), "HTTP 429") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestMetricsExportTestTimeout(t *testing.T) {
	saved := config.Timeout
	defer func() { config.Timeout = saved }()

	cmd := newMetricsExportTestCmd()
	cmd.Flags().DurationVar(&config.Timeout, "timeout", defaultTimeout, "")
	ctx, cancel := metricsExportTestCtx(cmd)
	defer cancel()
	if deadline, _ := ctx.Deadline(); time.Until(deadline) < metricsExportTestTimeout-5*time.Second {
		t.Fatalf("without --timeout the test should wait %v, got %v", metricsExportTestTimeout, time.Until(deadline))
	}

	if err := cmd.Flags().Set("timeout", "3s"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel = metricsExportTestCtx(cmd)
	defer cancel()
	if deadline, _ := ctx.Deadline(); time.Until(deadline) > 3*time.Second {
		t.Fatalf("an explicit --timeout must win, got %v", time.Until(deadline))
	}
}

func TestMetricsExportDelete(t *testing.T) {
	srv := newMetricsExportServer(t, 204, "")
	out, err := runTM(t, srv.URL, "", "metrics-export", "delete")
	if err != nil {
		t.Fatal(err)
	}
	if srv.method != http.MethodDelete || srv.path != "/api/v1/account/metrics-export" {
		t.Fatalf("request = %s %s", srv.method, srv.path)
	}
	if !strings.Contains(out, "deleted") {
		t.Fatalf("output %q", out)
	}

	notConfigured := newMetricsExportServer(t, 400, `{"error":"Metrics export is not configured"}`)
	if _, err := runTM(t, notConfigured.URL, "", "metrics-export", "delete"); err == nil ||
		!strings.Contains(err.Error(), "not configured") {
		t.Fatalf("err = %v", err)
	}
}

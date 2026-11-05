package cli

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const savedChecksJSON = `{"checks": [
  {"name": "status-ok", "step": "primary", "type": "status", "values": ["2xx", "301-302"]},
  {"name": "fast", "step": "primary", "type": "latency", "maxMs": 500},
  {"name": "no-error", "step": "primary", "type": "bodyNotContains", "text": "error\tcode"},
  {"name": "shipped", "step": "checkout", "type": "json", "path": "order.status", "equals": "shipped"},
  {"name": "has-id", "step": "checkout", "type": "json", "path": "data.items[0].id"},
  {"name": "json-ct", "step": "primary", "type": "header", "header": "content-type", "contains": "json"},
  {"name": "later", "step": "primary", "type": "regexMatch", "pattern": "^ok$"}
]}`

func TestParseChecksDocument(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want int
	}{
		{"array", `[{"name": "a", "type": "status", "values": ["2xx"]}, {"name": "b", "type": "latency", "maxMs": 1}]`, 2},
		{"object", `{"checks": [{"name": "a", "type": "status", "values": ["2xx"]}]}`, 1},
		{"BOM and whitespace", "\uFEFF\n  [ {\"name\": \"a\"} ]\n", 1},
		{"empty array removes all", `[]`, 0},
		{"empty object list removes all", `{"checks": []}`, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseChecksDocument([]byte(c.in), "test")
			if err != nil {
				t.Fatal(err)
			}
			if got == nil || len(got) != c.want {
				t.Fatalf("got %v, want %d checks (never nil, so [] is sent)", got, c.want)
			}
		})
	}
}

func TestParseChecksDocument_KeepsUnknownFields(t *testing.T) {
	got, err := parseChecksDocument([]byte(`[{"name": "a", "type": "status", "values": ["2xx"], "futureField": {"x": 1}}]`), "test")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got[0]), `"futureField": {"x": 1}`) {
		t.Fatalf("check was rewritten: %s", got[0])
	}
}

func TestParseChecksDocument_Errors(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"empty file", "  \n", "is empty"},
		{"missing checks key", `{"check": []}`, `no "checks" key`},
		{"other keys", `{"checks": [], "thresholds": [], "name": "x"}`, `unexpected key "name", "thresholds"`},
		{"null checks", `{"checks": null}`, `"checks" must be an array`},
		{"checks not an array", `{"checks": {"name": "a"}}`, `"checks" must be an array`},
		{"scalar document", `"status"`, "expected a JSON array"},
		{"null document", `null`, "expected a JSON array"},
		{"check not an object", `[{"name": "a"}, "status"]`, "check 2 is not a JSON object"},
		{"null check", `[null]`, "check 1 is not a JSON object"},
		{"invalid JSON", `[{"name": "a",}]`, "invalid character"},
		{"trailing data", `[] []`, "invalid character"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := parseChecksDocument([]byte(c.in), "--file checks.json")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got error %v, want one containing %q", err, c.want)
			}
			if !strings.HasPrefix(err.Error(), "--file checks.json") {
				t.Errorf("error %q should name the source", err)
			}
		})
	}
}

func TestProfilesChecksShow(t *testing.T) {
	srv := newMetricsExportServer(t, 200, `{"id": 42, "name": "checkout", `+strings.TrimPrefix(savedChecksJSON, "{"))
	out, err := runTM(t, srv.URL, "", "profiles", "checks", "show", "42")
	if err != nil {
		t.Fatal(err)
	}
	if srv.method != http.MethodGet || srv.path != "/api/v1/profiles/42" {
		t.Fatalf("request = %s %s", srv.method, srv.path)
	}
	for _, want := range []string{
		"NAME       STEP      TYPE             CONDITION\n",
		"status-ok  primary   status           2xx, 301-302\n",
		"fast       primary   latency          within 500 ms\n",
		`no-error   primary   bodyNotContains  "error\tcode"` + "\n",
		`shipped    checkout  json             order.status = "shipped"` + "\n",
		"has-id     checkout  json             data.items[0].id exists\n",
		`json-ct    primary   header           content-type contains "json"` + "\n",
		// A type this CLI doesn't know yet still shows what it checks.
		`later      primary   regexMatch       {"name":"later","step":"primary","type":"regexMatch","pattern":"^ok$"}`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestProfilesChecksShow_JSONRoundTripsIntoSet(t *testing.T) {
	srv := newMetricsExportServer(t, 200, `{"id": 42, `+strings.TrimPrefix(savedChecksJSON, "{"))
	out, err := runTM(t, srv.URL, "", "profiles", "checks", "show", "42", "--json")
	if err != nil {
		t.Fatal(err)
	}
	checks, err := parseChecksDocument([]byte(out), "show --json")
	if err != nil {
		t.Fatalf("show --json output isn't accepted by set: %v\n%s", err, out)
	}
	if len(checks) != 7 || !strings.Contains(out, `"pattern": "^ok$"`) {
		t.Fatalf("show --json lost checks or fields:\n%s", out)
	}
}

func TestProfilesChecksShow_None(t *testing.T) {
	for _, body := range []string{`{"id": 42, "checks": []}`, `{"id": 42}`} {
		srv := newMetricsExportServer(t, 200, body)
		out, err := runTM(t, srv.URL, "", "profiles", "checks", "show", "42")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "Profile 42 has no checks") {
			t.Errorf("%s: output %q", body, out)
		}
		out, err = runTM(t, srv.URL, "", "profiles", "checks", "show", "42", "--json")
		if err != nil || strings.TrimSpace(out) != `{
  "checks": []
}` {
			t.Errorf("%s: --json output %q, err %v", body, out, err)
		}
	}
}

func TestProfilesChecksSet_SendsTheFileAndPrintsTheSavedChecks(t *testing.T) {
	file := filepath.Join(t.TempDir(), "checks.json")
	content := `[{"name": "status-ok", "type": "status", "values": ["2xx"]}, {"name": "fast", "type": "latency", "maxMs": 500, "futureField": true}]`
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		args  []string
		stdin string
	}{
		{"file", []string{"--file", file}, ""},
		{"stdin, object form", []string{"--file", "-"}, `{"checks": ` + content + `}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := newMetricsExportServer(t, 200, `{"checks": [
			  {"name": "status-ok", "step": "primary", "type": "status", "values": ["2xx"]},
			  {"name": "fast", "step": "primary", "type": "latency", "maxMs": 500}]}`)
			out, err := runTM(t, srv.URL, c.stdin, append([]string{"profiles", "checks", "set", "42"}, c.args...)...)
			if err != nil {
				t.Fatal(err)
			}
			if srv.method != http.MethodPut || srv.path != "/api/v1/profiles/42/checks" {
				t.Fatalf("request = %s %s", srv.method, srv.path)
			}
			var want map[string]any
			if err := json.Unmarshal([]byte(`{"checks": `+content+`}`), &want); err != nil {
				t.Fatal(err)
			}
			gotJSON, _ := json.Marshal(srv.body)
			wantJSON, _ := json.Marshal(want)
			if string(gotJSON) != string(wantJSON) {
				t.Fatalf("body = %s, want %s", gotJSON, wantJSON)
			}
			for _, w := range []string{"Saved 2 check(s) on profile 42", "status-ok  primary  status", "within 500 ms"} {
				if !strings.Contains(out, w) {
					t.Errorf("output missing %q:\n%s", w, out)
				}
			}
		})
	}
}

func TestProfilesChecksSet_EmptyArrayRemovesAll(t *testing.T) {
	srv := newMetricsExportServer(t, 200, `{"checks": []}`)
	out, err := runTM(t, srv.URL, "[]\n", "profiles", "checks", "set", "42", "--file", "-")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := json.Marshal(srv.body); string(got) != `{"checks":[]}` {
		t.Fatalf("body = %s; [] must be sent, not dropped", got)
	}
	if !strings.Contains(out, "Removed every check from profile 42") {
		t.Fatalf("output %q", out)
	}
}

func TestProfilesChecksSet_JSONOutput(t *testing.T) {
	srv := newMetricsExportServer(t, 200, `{"checks": [{"name": "ok", "step": "primary", "type": "status", "values": ["2xx"]}]}`)
	out, err := runTM(t, srv.URL, `[{"name": "ok", "type": "status", "values": ["2xx"]}]`,
		"profiles", "checks", "set", "42", "--file", "-", "--json")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"step": "primary"`) || strings.Contains(out, "Saved") {
		t.Fatalf("--json should print only the normalised checks:\n%s", out)
	}
}

func TestProfilesChecksSet_RejectsBadInputBeforeCallingTheServer(t *testing.T) {
	srv := newMetricsExportServer(t, 200, `{"checks": []}`)
	cases := []struct {
		name  string
		args  []string
		stdin string
		want  string
	}{
		{"no --file", nil, "", `required flag(s) "file" not set`},
		{"missing file", []string{"--file", filepath.Join(t.TempDir(), "nope.json")}, "", "--file"},
		{"blank path", []string{"--file", " "}, "", "--file must not be empty"},
		{"empty stdin", []string{"--file", "-"}, "", "is empty"},
		{"mistyped key", []string{"--file", "-"}, `{"chekcs": []}`, `no "checks" key`},
		{"bad profile id", []string{"--file", "-"}, `[]`, "invalid profile id"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			id := "42"
			if c.name == "bad profile id" {
				id = "forty-two"
			}
			_, err := runTM(t, srv.URL, c.stdin, append([]string{"profiles", "checks", "set", id}, c.args...)...)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got error %v, want one containing %q", err, c.want)
			}
		})
	}
	if srv.hits != 0 {
		t.Fatalf("invalid input reached the server %d times", srv.hits)
	}
}

func TestProfilesChecksSet_ServerRejection(t *testing.T) {
	srv := newMetricsExportServer(t, 400, `{"error": "Check 2: unknown type 'regex'. Use one of status, latency, ..."}`)
	_, err := runTM(t, srv.URL, `[{"name": "a", "type": "status", "values": ["2xx"]}, {"name": "b", "type": "regex"}]`,
		"profiles", "checks", "set", "42", "--file", "-")
	if err == nil || !strings.Contains(err.Error(), "Check 2: unknown type 'regex'") || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("err = %v", err)
	}
}

func TestProfilesChecksSet_ResponseWithoutChecksIsAnError(t *testing.T) {
	srv := newMetricsExportServer(t, 200, `{}`)
	_, err := runTM(t, srv.URL, `[]`, "profiles", "checks", "set", "42", "--file", "-")
	if err == nil || !strings.Contains(err.Error(), "no checks field") {
		t.Fatalf("err = %v", err)
	}
}

package cli

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// historyRequests runs `tm history requests` against a server that answers
// with handler, and returns what it printed.
func historyRequests(t *testing.T, handler http.HandlerFunc, args ...string) (string, error) {
	t.Helper()
	server := httptest.NewServer(handler)
	defer server.Close()
	saved := config
	defer func() { config = saved }()
	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(append([]string{"--base-url", server.URL, "--api-key", "tm_placeholder", "history", "requests"}, args...))
	err := root.Execute()
	return out.String(), err
}

func TestHistoryRequestsPrintsWhatTheServerSends(t *testing.T) {
	var asked string
	handler := func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.String()
		_, _ = fmt.Fprint(w, "{\"status\":503}\n{\"status\":0}\n")
	}

	out, err := historyRequests(t, handler, "1234")
	if err != nil || out != "{\"status\":503}\n{\"status\":0}\n" {
		t.Fatalf("got %q, %v", out, err)
	}
	if asked != "/api/v1/history/1234/requests?format=jsonl" {
		t.Fatalf("asked for %s", asked)
	}

	if _, err = historyRequests(t, handler, "1234", "--failed", "--format", "csv", "--limit", "20"); err != nil {
		t.Fatal(err)
	}
	if asked != "/api/v1/history/1234/requests?format=csv&failed=true&limit=20" {
		t.Fatalf("asked for %s", asked)
	}
}

func TestHistoryRequestsSavesOnlyAWholeDownload(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "requests.csv")
	if err := os.WriteFile(file, []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Breaks off: fewer bytes than announced.
	_, err := historyRequests(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = fmt.Fprint(w, "time,status\r\n")
	}, "7", "-o", file)
	if err == nil {
		t.Fatal("a broken download must fail")
	}
	assertOnlyFile(t, dir, "requests.csv", "before")

	out, err := historyRequests(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "time,status\r\n")
	}, "7", "--output", file)
	if err != nil || out != "" {
		t.Fatalf("got %q, %v", out, err)
	}
	assertOnlyFile(t, dir, "requests.csv", "time,status\r\n")
}

func assertOnlyFile(t *testing.T, dir, name, content string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != name {
		t.Fatalf("want only %s, got %v, %v", name, entries, err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, name)); string(got) != content {
		t.Fatalf("want %q, got %q", content, got)
	}
}

func TestHistoryRequestsReportsWhyThereAreNone(t *testing.T) {
	refuse := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = fmt.Fprint(w, body)
		}
	}
	for name, test := range map[string]struct {
		handler http.HandlerFunc
		args    []string
		want    string
	}{
		"none kept":  {refuse(400, `{"error":"This run kept no single requests."}`), []string{"7"}, "kept no single requests"},
		"old server": {refuse(404, `{"error":"Not found"}`), []string{"7"}, "update it"},
		"format":     {nil, []string{"7", "--format", "xml"}, "--format must be csv or jsonl"},
		"limit":      {nil, []string{"7", "--limit", "0"}, "--limit must be at least 1"},
		"id":         {nil, []string{"seven"}, "invalid run id"},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "out")
			_, err := historyRequests(t, test.handler, append(test.args, "-o", file)...)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("want an error with %q, got %v", test.want, err)
			}
			if _, statErr := os.Stat(file); statErr == nil {
				t.Fatal("nothing to save, yet there is a file")
			}
		})
	}
}

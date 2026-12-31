package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// secretsServer keeps what is PUT and, as the real one, never gives a value back.
func secretsServer(t *testing.T) (*httptest.Server, map[string]string) {
	t.Helper()
	stored := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/api/v1/secrets"), "/")
		w.Header().Set("Content-Type", "application/json")
		info := func(name string) map[string]any {
			return map[string]any{"name": name, "updatedAt": "2026-12-31T10:00:00Z"}
		}
		switch {
		case r.Method == http.MethodGet && name == "":
			all := []any{}
			for name := range stored {
				all = append(all, info(name))
			}
			_ = json.NewEncoder(w).Encode(all)
		case r.Method == http.MethodPut:
			var body struct{ Value string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			stored[name] = body.Value
			_ = json.NewEncoder(w).Encode(info(name))
		case r.Method == http.MethodDelete && name != "used":
			delete(stored, name)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Can't delete used: it is used by profile Checkout"})
		}
	}))
	t.Cleanup(server.Close)
	return server, stored
}

func TestSecretsSetTakesTheValueFromStdinAFileOrTheEnvironment(t *testing.T) {
	server, stored := secretsServer(t)
	t.Setenv("TM_TEST_SECRET", "placeholder-env")
	for _, c := range []struct {
		stdin string
		args  []string
		want  string
	}{
		{"placeholder-stdin\n", nil, "placeholder-stdin"},
		{"placeholder-stdin\r\n", []string{"--file", "-"}, "placeholder-stdin"},
		{"\uFEFFplaceholder-stdin\r\n", nil, "placeholder-stdin"}, // as Windows editors save it
		{" one\ntwo \n\n", nil, " one\ntwo \n"},                   // only the last line break goes
		{"ignored", []string{"--file", writeModule(t, "key.pem", "\uFEFFplaceholder\nfile\n")}, "placeholder\nfile"},
		{"ignored", []string{"--from-env", "TM_TEST_SECRET"}, "placeholder-env"},
	} {
		out, err := runTM(t, server.URL, c.stdin, append([]string{"secrets", "set", "api-key"}, c.args...)...)
		if err != nil || stored["api-key"] != c.want {
			t.Errorf("%v: stored %q, %v", c.args, stored["api-key"], err)
		}
		if out != "Stored api-key\n" {
			t.Errorf("%v: output %q", c.args, out)
		}
	}

	out, err := runTM(t, server.URL, "", "secrets", "list")
	if err != nil || !strings.Contains(out, "api-key") || strings.Contains(out, "placeholder") {
		t.Fatalf("list: %q, %v", out, err)
	}
	if _, err = runTM(t, server.URL, "", "secrets", "delete", "api-key"); err != nil || len(stored) != 0 {
		t.Fatalf("delete: %v, stored %v", err, stored)
	}
	if _, err = runTM(t, server.URL, "", "secrets", "delete", "used"); err == nil ||
		!strings.Contains(err.Error(), "used by profile Checkout") {
		t.Fatalf("delete one in use: %v", err)
	}
}

func TestSecretsSetRefusesWithoutQuotingTheValue(t *testing.T) {
	server, stored := secretsServer(t)
	for _, c := range []struct {
		stdin string
		args  []string
		want  string
	}{
		{"", []string{"api-key", "placeholder-arg"}, "can't be an argument"},
		{"placeholder\xff\xfe", []string{"api-key"}, "isn't UTF-8 text"},
		{"", []string{"api-key", "--file", writeModule(t, "hmac.key", "placeholder\x80")}, "isn't UTF-8 text"},
		{"", []string{}, "name of the secret is missing"},
		{"", []string{"api-key"}, "the value is empty"},
		{" \n", []string{"api-key"}, "the value is empty"},
		{"x", []string{"placeholder+value/=="}, "a secret's name is"},
		{"x", []string{"api-key", "--from-env", "TM_TEST_NOT_SET"}, "TM_TEST_NOT_SET isn't set"},
		{"x", []string{"api-key", "--file", filepath.Join(t.TempDir(), "missing")}, "--file"},
		{"x", []string{"api-key", "--file", "a", "--from-env", "B"}, "none of the others can be"},
	} {
		out, err := runTM(t, server.URL, c.stdin, append([]string{"secrets", "set"}, c.args...)...)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: error %v", c.args, err)
		} else if strings.Contains(out+err.Error(), "placeholder") {
			t.Errorf("%v: quotes the value: %q %v", c.args, out, err)
		}
	}
	if len(stored) != 0 {
		t.Fatalf("stored %v", stored)
	}
}

package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// modulesServer keeps what is PUT, as the real one does, and refuses a module
// named "broken".
func modulesServer(t *testing.T) (*httptest.Server, map[string]string) {
	t.Helper()
	stored := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/api/v1/script-modules")
		name = strings.TrimPrefix(name, "/")
		w.Header().Set("Content-Type", "application/json")
		info := func(name string) map[string]any {
			return map[string]any{"name": name, "size": len(stored[name]), "updatedAt": "2026-12-29T10:00:00Z"}
		}
		switch {
		case r.Method == http.MethodGet && name == "":
			all := []any{}
			for name := range stored {
				all = append(all, info(name))
			}
			_ = json.NewEncoder(w).Encode(all)
		case r.Method == http.MethodPut && name != "broken":
			var body struct{ Source string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			stored[name] = body.Source
			_ = json.NewEncoder(w).Encode(info(name))
		case r.Method == http.MethodGet && stored[name] != "":
			module := info(name)
			module["source"] = stored[name]
			_ = json.NewEncoder(w).Encode(module)
		case r.Method == http.MethodDelete:
			delete(stored, name)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "refused " + name})
		}
	}))
	t.Cleanup(server.Close)
	return server, stored
}

func writeModule(t *testing.T, name, source string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestModulesPushStoresFilesUnderTheirNames(t *testing.T) {
	server, stored := modulesServer(t)
	helpers := writeModule(t, "helpers.js", "\uFEFFexport const a = '✓';")
	library := writeModule(t, "d3.v7.min.js", "module.exports = 1;")
	out, err := runTM(t, server.URL, "", "modules", "push", helpers, library)
	if err != nil {
		t.Fatal(err)
	}
	if stored["helpers"] != "export const a = '✓';" || stored["d3.v7.min"] != "module.exports = 1;" || len(stored) != 2 {
		t.Fatalf("stored %v", stored)
	}
	if !strings.Contains(out, "Stored helpers (23 bytes)") {
		t.Fatalf("output %q", out)
	}

	if _, err := runTM(t, server.URL, "var b;", "modules", "push", "-", "--name", "b.js"); err != nil || stored["b"] != "var b;" {
		t.Fatalf("from stdin: %v, stored %v", err, stored)
	}
	out, err = runTM(t, server.URL, "", "modules", "get", "helpers.js")
	if err != nil || out != stored["helpers"] {
		t.Fatalf("get gives the source as it is: %q, %v", out, err)
	}
	out, err = runTM(t, server.URL, "", "modules", "list")
	if err != nil || !strings.Contains(out, "d3.v7.min") || !strings.Contains(out, "2026-12-29T10:00:00Z") {
		t.Fatalf("list: %q, %v", out, err)
	}
	if _, err = runTM(t, server.URL, "", "modules", "delete", "b"); err != nil || len(stored) != 2 {
		t.Fatalf("delete: %v, stored %v", err, stored)
	}
}

func TestModulesPushSendsNothingWhenAFileCannotBeUsed(t *testing.T) {
	server, stored := modulesServer(t)
	good := writeModule(t, "good.js", "var a;")
	for _, args := range [][]string{
		{good, filepath.Join(t.TempDir(), "missing.js")},
		{good, writeModule(t, "good.js", "var b;")}, // the same name from another folder
		{good, "-"},
		{good, good, "--name", "x"},
		{good, "--name", "a/b"},
		{good, "--name", ".."},
	} {
		if _, err := runTM(t, server.URL, "", append([]string{"modules", "push"}, args...)...); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
	if len(stored) != 0 {
		t.Fatalf("stored %v", stored)
	}
}

func TestModulesPushNamesTheRefusedModule(t *testing.T) {
	server, _ := modulesServer(t)
	_, err := runTM(t, server.URL, "", "modules", "push", writeModule(t, "broken.js", "export const = 1"))
	if err == nil || !strings.HasPrefix(err.Error(), "broken: ") || !strings.Contains(err.Error(), "refused broken") {
		t.Fatalf("error %v", err)
	}
}

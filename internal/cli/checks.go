package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/trafficmorph-gif/tm-cli/internal/api"
)

func newProfilesChecksCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "checks",
		Short: "Show or replace a profile's response checks",
		Long: `Checks are assertions on every response of a step, counted as passed or failed:
the status code, the latency, text in the body, a JSON value, or a header. Runs
report the counts live and in history, and a "checks" threshold fails the run
(or, with abortOnFail, stops it) when too few pass.`,
	}
	cmd.AddCommand(newProfilesChecksShowCmd())
	cmd.AddCommand(newProfilesChecksSetCmd())
	return cmd
}

func newProfilesChecksShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:         "show <profile-id>",
		Short:       "List a profile's checks; --json prints them in the form set --file reads",
		Args:        cobra.ExactArgs(1),
		Annotations: authRequired(),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseInt64(args[0])
			if err != nil {
				return fmt.Errorf("invalid profile id %q: %w", args[0], err)
			}
			c, err := api.NewClientWithResponses(config.BaseURL,
				api.WithRequestEditorFn(apiKeyRequestEditor(config.APIKey)))
			if err != nil {
				return err
			}
			ctx, cancel := shortCtx()
			defer cancel()

			resp, err := c.GetProfileWithResponse(ctx, id)
			if err != nil {
				return err
			}
			if resp.StatusCode() >= 400 {
				return errorFromResponse(resp.StatusCode(), resp.Body)
			}
			// Raw JSON rather than api.CheckRule, so --json keeps fields this
			// CLI doesn't know yet and a show | edit | set round trip loses nothing.
			var profile struct {
				Checks []json.RawMessage `json:"checks"`
			}
			if err := json.Unmarshal(resp.Body, &profile); err != nil {
				return fmt.Errorf("decode profile: %w", err)
			}
			checks := profile.Checks
			if checks == nil {
				checks = []json.RawMessage{}
			}
			if config.JSON {
				return writeJSON(cmd.OutOrStdout(), map[string]interface{}{"checks": checks})
			}
			if len(checks) == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "Profile %d has no checks. Add some with: tm profiles checks set %d --file checks.json\n", id, id)
				return nil
			}
			return printChecks(cmd.OutOrStdout(), checks)
		},
	}
}

func newProfilesChecksSetCmd() *cobra.Command {
	var file string
	cmd := &cobra.Command{
		Use:   "set <profile-id> --file <checks.json>",
		Short: "Replace all of a profile's checks with the ones in a JSON file",
		Long: `Replaces ALL of the profile's checks with the ones in the file and leaves every
other setting alone. The file holds a JSON array of checks, or an object
{"checks": [...]} such as the output of "tm profiles checks show --json".
"--file -" reads standard input. An empty array removes every check. Runs
already in progress keep the checks they started with.

Each check has a name (letters, digits, _ . -; unique per step), a type, and
optionally the step it applies to: "primary" (the profile's own request, the
default) or a follow-up step name. By type:

  status           "values": codes, classes or ranges, e.g. ["2xx", "301-302"]
  latency          "maxMs": the response arrived within this many ms
  bodyContains     "text": the body contains it (case-sensitive)
  bodyNotContains  "text": the body doesn't contain it
  json             "path" like "data.items[0].id" exists; optional "equals"
  header           "header" is present; optional "equals" or "contains"

Up to 20 checks. The server validates them and the error names the offending
check. Prints the checks as saved (e.g. with the step filled in).`,
		Example: `  # checks.json:
  # [
  #   {"name": "status-ok", "type": "status", "values": ["2xx"]},
  #   {"name": "fast", "type": "latency", "maxMs": 500},
  #   {"name": "shipped", "step": "checkout", "type": "json", "path": "order.status", "equals": "shipped"}
  # ]
  tm profiles checks set 42 --file checks.json

  # Copy one profile's checks to another
  tm profiles checks show 42 --json | tm profiles checks set 43 --file -

  # Remove every check
  echo '[]' | tm profiles checks set 42 --file -`,
		Args:        cobra.ExactArgs(1),
		Annotations: authRequired(),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseInt64(args[0])
			if err != nil {
				return fmt.Errorf("invalid profile id %q: %w", args[0], err)
			}
			checks, err := readChecksFile(file, cmd.InOrStdin())
			if err != nil {
				return err
			}
			body, err := json.Marshal(map[string]interface{}{"checks": checks})
			if err != nil {
				return fmt.Errorf("encode checks: %w", err)
			}

			c, err := api.NewClientWithResponses(config.BaseURL,
				api.WithRequestEditorFn(apiKeyRequestEditor(config.APIKey)))
			if err != nil {
				return err
			}
			ctx, cancel := shortCtx()
			defer cancel()

			// The raw-body variant, so check fields this CLI doesn't model
			// still reach the server.
			resp, err := c.ReplaceChecksWithBodyWithResponse(ctx, id, "application/json", bytes.NewReader(body))
			if err != nil {
				return err
			}
			if resp.StatusCode() >= 400 {
				return errorFromResponse(resp.StatusCode(), resp.Body)
			}
			var saved struct {
				Checks *[]json.RawMessage `json:"checks"`
			}
			if err := json.Unmarshal(resp.Body, &saved); err != nil {
				return fmt.Errorf("decode saved checks: %w", err)
			}
			if saved.Checks == nil {
				return fmt.Errorf("decode saved checks: response has no checks field")
			}
			if config.JSON {
				return writeJSON(cmd.OutOrStdout(), map[string]interface{}{"checks": *saved.Checks})
			}
			if len(*saved.Checks) == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "Removed every check from profile %d.\n", id)
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Saved %d check(s) on profile %d:\n", len(*saved.Checks), id)
			return printChecks(cmd.OutOrStdout(), *saved.Checks)
		},
	}
	cmd.Flags().StringVar(&file, "file", "",
		`JSON file with the checks: an array, or {"checks": [...]} ("-" reads stdin)`)
	_ = cmd.MarkFlagRequired("file")
	return cmd
}

// readChecksFile reads path ("-" = stdin) and parses it with parseChecksDocument.
func readChecksFile(path string, stdin io.Reader) ([]json.RawMessage, error) {
	if path == "-" {
		data, err := io.ReadAll(stdin)
		if err != nil {
			return nil, fmt.Errorf("--file (stdin): %w", err)
		}
		return parseChecksDocument(data, "--file (stdin)")
	}
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("--file must not be empty")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("--file: %w", err)
	}
	return parseChecksDocument(data, "--file "+path)
}

// parseChecksDocument accepts a JSON array of check objects, or an object
// whose only key is "checks" holding that array. Each check is kept as raw
// JSON for the server to validate. An object without "checks", or with other
// keys, is refused rather than read as "no checks" (which would remove them
// all) or as a request to change settings this command doesn't touch.
func parseChecksDocument(data []byte, source string) ([]json.RawMessage, error) {
	data = bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\uFEFF")))
	const shape = `a JSON array of checks or {"checks": [...]}`
	if len(data) == 0 {
		return nil, fmt.Errorf("%s is empty; expected %s (use [] to remove every check)", source, shape)
	}

	var checks []json.RawMessage
	switch data[0] {
	case '[':
		if err := json.Unmarshal(data, &checks); err != nil {
			return nil, fmt.Errorf("%s: %w", source, err)
		}
	case '{':
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("%s: %w", source, err)
		}
		raw, ok := doc["checks"]
		if !ok {
			return nil, fmt.Errorf(`%s: the object has no "checks" key; expected %s`, source, shape)
		}
		var extra []string
		for key := range doc {
			if key != "checks" {
				extra = append(extra, fmt.Sprintf("%q", key))
			}
		}
		if len(extra) > 0 {
			sort.Strings(extra)
			return nil, fmt.Errorf(`%s: unexpected key %s next to "checks"; this command only replaces checks`,
				source, strings.Join(extra, ", "))
		}
		if err := json.Unmarshal(raw, &checks); err != nil || checks == nil {
			return nil, fmt.Errorf(`%s: "checks" must be an array`, source)
		}
	default:
		return nil, fmt.Errorf("%s: expected %s", source, shape)
	}

	for i, check := range checks {
		if trimmed := bytes.TrimSpace(check); len(trimmed) == 0 || trimmed[0] != '{' {
			return nil, fmt.Errorf("%s: check %d is not a JSON object", source, i+1)
		}
	}
	if checks == nil {
		checks = []json.RawMessage{}
	}
	return checks, nil
}

// printChecks renders checks as a NAME / STEP / TYPE / CONDITION table.
func printChecks(out io.Writer, checks []json.RawMessage) error {
	tw := newTabWriter(out)
	fmt.Fprintln(tw, "NAME\tSTEP\tTYPE\tCONDITION")
	for _, raw := range checks {
		var rule api.CheckRule
		if err := json.Unmarshal(raw, &rule); err != nil {
			fmt.Fprintf(tw, "\t\t\t%s\n", compactJSON(raw))
			continue
		}
		step := formatStrPtr(rule.Step)
		if step == "" {
			step = "primary"
		}
		ruleType := ""
		if rule.Type != nil {
			ruleType = string(*rule.Type)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", formatStrPtr(rule.Name), step, ruleType, describeCheckCondition(rule, raw))
	}
	return tw.Flush()
}

// describeCheckCondition says what a check asserts, e.g. `within 500 ms` or
// `order.status = "shipped"`. Free text is quoted so tabs and newlines can't
// break the table. A type this CLI doesn't know is shown as its raw JSON.
func describeCheckCondition(rule api.CheckRule, raw json.RawMessage) string {
	ruleType := ""
	if rule.Type != nil {
		ruleType = string(*rule.Type)
	}
	// String literals rather than the generated constants, whose names
	// oapi-codegen changes when another enum gains the same value.
	switch ruleType {
	case "status":
		if rule.Values == nil {
			return ""
		}
		return strings.Join(*rule.Values, ", ")
	case "latency":
		if rule.MaxMs == nil {
			return ""
		}
		return fmt.Sprintf("within %d ms", *rule.MaxMs)
	case "bodyContains", "bodyNotContains":
		return fmt.Sprintf("%q", formatStrPtr(rule.Text))
	case "json":
		if rule.Equals != nil {
			return fmt.Sprintf("%s = %q", formatStrPtr(rule.Path), *rule.Equals)
		}
		return formatStrPtr(rule.Path) + " exists"
	case "header":
		switch {
		case rule.Equals != nil:
			return fmt.Sprintf("%s = %q", formatStrPtr(rule.Header), *rule.Equals)
		case rule.Contains != nil:
			return fmt.Sprintf("%s contains %q", formatStrPtr(rule.Header), *rule.Contains)
		default:
			return formatStrPtr(rule.Header) + " present"
		}
	default:
		return compactJSON(raw)
	}
}

func compactJSON(raw json.RawMessage) string {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return string(raw)
	}
	return buf.String()
}

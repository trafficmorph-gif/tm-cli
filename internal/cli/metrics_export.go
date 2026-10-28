package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/trafficmorph-gif/tm-cli/internal/api"
)

// metricsExportTestTimeout bounds `tm metrics-export test` when --timeout
// isn't given: the server waits up to ~25 s on a slow endpoint, longer
// than the default per-call timeout.
const metricsExportTestTimeout = 40 * time.Second

// headerNameRE is the RFC 9110 token rule the server also applies to
// header names (it additionally caps them at 64 characters).
var headerNameRE = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")

// envVarNameRE matches a POSIX environment variable name.
var envVarNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func newMetricsExportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "metrics-export",
		Short: "Configure pushing live run metrics to your OTLP backend",
		Long: `Push live run metrics to your own observability backend over OTLP/HTTP
(Prometheus 3.x with its OTLP receiver, an OpenTelemetry Collector, or any
vendor that accepts OTLP). One destination per account; while it's enabled,
every run exports its metrics every interval, plus a final export when the run
ends. Available on the Team and Business plans and on self-hosted installs.

Header values (usually the backend's API key) are write-only: they are stored
encrypted and no command or API call ever returns them, only their names.`,
	}
	cmd.AddCommand(newMetricsExportShowCmd())
	cmd.AddCommand(newMetricsExportSetCmd())
	cmd.AddCommand(newMetricsExportTestCmd())
	cmd.AddCommand(newMetricsExportDeleteCmd())
	return cmd
}

func newMetricsExportClient() (*api.ClientWithResponses, error) {
	return api.NewClientWithResponses(config.BaseURL,
		api.WithRequestEditorFn(apiKeyRequestEditor(config.APIKey)))
}

func newMetricsExportShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:         "show",
		Short:       "Show the metrics export settings (header names only) and the latest export outcome",
		Args:        cobra.NoArgs,
		Annotations: authRequired(),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newMetricsExportClient()
			if err != nil {
				return err
			}
			ctx, cancel := shortCtx()
			defer cancel()

			resp, err := c.GetMetricsExportWithResponse(ctx)
			if err != nil {
				return err
			}
			if resp.StatusCode() >= 400 {
				return errorFromResponse(resp.StatusCode(), resp.Body)
			}
			var cfg api.MetricsExportConfig
			if err := json.Unmarshal(resp.Body, &cfg); err != nil {
				return fmt.Errorf("decode metrics export settings: %w", err)
			}
			if config.JSON {
				return writeJSON(cmd.OutOrStdout(), cfg)
			}
			return printMetricsExportConfig(cmd.OutOrStdout(), cfg)
		},
	}
}

// metricsExportSetFlags holds the raw `set` flag values; whether each
// was given at all is read from the FlagSet, since omitted means
// "keep the saved value".
type metricsExportSetFlags struct {
	endpoint     string
	interval     int
	temporality  string
	enable       bool
	disable      bool
	headerFile   string
	headerEnv    []string
	clearHeaders bool
}

func newMetricsExportSetCmd() *cobra.Command {
	var f metricsExportSetFlags
	cmd := &cobra.Command{
		Use:   "set",
		Short: "Create or update the metrics export settings",
		Long: `Creates or updates the metrics export settings. Only the flags you pass are
changed; everything else keeps its saved value. --endpoint is required the
first time.

Header values are never taken from command-line arguments, so they stay out of
shell history and process listings. Read them from a file or from environment
variables instead:

  --header-file PATH      one "Name: value" per line; blank lines and lines
                          starting with # are ignored. "-" reads standard input.
  --header-env Name=VAR   the value of header Name is read from environment
                          variable VAR (pass the variable's name, not $VAR).
                          Repeatable.
  --clear-headers         remove every saved header.

Passing --header-file or --header-env replaces ALL saved headers with the ones
given; without any header flag the saved headers are kept.`,
		Example: `  # First save: endpoint plus an Authorization header read from $OTLP_AUTH
  # (e.g. "Bearer <your-token>", injected by your CI secret store)
  tm metrics-export set --endpoint https://otlp.example.com/v1/metrics \
      --header-env Authorization=OTLP_AUTH

  # Headers from a file, delta temporality, export every 15 s
  tm metrics-export set --header-file ./otlp-headers.txt --temporality delta --interval 15

  # Pause exporting without losing the settings
  tm metrics-export set --disable`,
		Args:        cobra.NoArgs,
		Annotations: authRequired(),
		RunE: func(cmd *cobra.Command, args []string) error {
			body, err := buildMetricsExportRequest(cmd.Flags(), f, cmd.InOrStdin(), os.LookupEnv)
			if err != nil {
				return err
			}
			c, err := newMetricsExportClient()
			if err != nil {
				return err
			}
			ctx, cancel := shortCtx()
			defer cancel()

			resp, err := c.SaveMetricsExportWithResponse(ctx, body)
			if err != nil {
				return err
			}
			if resp.StatusCode() >= 400 {
				return errorFromResponse(resp.StatusCode(), resp.Body)
			}
			var cfg api.MetricsExportConfig
			if err := json.Unmarshal(resp.Body, &cfg); err != nil {
				return fmt.Errorf("decode saved metrics export settings: %w", err)
			}
			if config.JSON {
				return writeJSON(cmd.OutOrStdout(), cfg)
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Metrics export settings saved.")
			return printMetricsExportConfig(cmd.OutOrStdout(), cfg)
		},
	}
	cmd.Flags().StringVar(&f.endpoint, "endpoint", "",
		"OTLP/HTTP metrics endpoint including its path, e.g. https://otlp.example.com/v1/metrics")
	cmd.Flags().IntVar(&f.interval, "interval", 0,
		"Seconds between exports while a run is live (5-60)")
	cmd.Flags().StringVar(&f.temporality, "temporality", "",
		"cumulative (running totals; required by Prometheus) or delta")
	cmd.Flags().BoolVar(&f.enable, "enable", false, "Export metrics from every run")
	cmd.Flags().BoolVar(&f.disable, "disable", false, "Stop exporting but keep the settings")
	cmd.Flags().StringVar(&f.headerFile, "header-file", "",
		`Read headers from PATH, one "Name: value" per line ("-" for stdin); replaces all saved headers`)
	cmd.Flags().StringArrayVar(&f.headerEnv, "header-env", nil,
		"Header Name=ENV_VAR whose value is read from ENV_VAR; repeatable; replaces all saved headers")
	cmd.Flags().BoolVar(&f.clearHeaders, "clear-headers", false, "Remove all saved headers")
	cmd.MarkFlagsMutuallyExclusive("enable", "disable")
	cmd.MarkFlagsMutuallyExclusive("clear-headers", "header-file")
	cmd.MarkFlagsMutuallyExclusive("clear-headers", "header-env")
	return cmd
}

// buildMetricsExportRequest turns the `set` flags into the PUT body.
// Flags that weren't given stay nil so the server keeps the saved value;
// headers are only sent when a header flag was given. Mutual exclusion
// between flags is enforced by cobra before RunE.
func buildMetricsExportRequest(flags *pflag.FlagSet, f metricsExportSetFlags, stdin io.Reader,
	lookupEnv func(string) (string, bool)) (api.MetricsExportConfigRequest, error) {
	var req api.MetricsExportConfigRequest
	changed := false

	if flags.Changed("endpoint") {
		endpoint := strings.TrimSpace(f.endpoint)
		if endpoint == "" {
			return req, fmt.Errorf("--endpoint must not be empty")
		}
		req.Endpoint = &endpoint
		changed = true
	}
	if flags.Changed("interval") {
		interval := int32(f.interval)
		if int(interval) != f.interval {
			return req, fmt.Errorf("--interval %d is out of range", f.interval)
		}
		req.IntervalSeconds = &interval
		changed = true
	}
	if flags.Changed("temporality") {
		var t api.MetricsExportConfigRequestTemporality
		switch strings.ToLower(strings.TrimSpace(f.temporality)) {
		case "cumulative":
			t = api.MetricsExportConfigRequestTemporalityCUMULATIVE
		case "delta":
			t = api.MetricsExportConfigRequestTemporalityDELTA
		default:
			return req, fmt.Errorf("--temporality must be cumulative or delta, got %q", f.temporality)
		}
		req.Temporality = &t
		changed = true
	}
	if flags.Changed("enable") {
		enabled := f.enable
		req.Enabled = &enabled
		changed = true
	}
	if flags.Changed("disable") {
		enabled := !f.disable
		req.Enabled = &enabled
		changed = true
	}

	switch {
	case flags.Changed("clear-headers"):
		if f.clearHeaders {
			empty := map[string]string{}
			req.Headers = &empty
			changed = true
		}
	case flags.Changed("header-file") || flags.Changed("header-env"):
		headers := map[string]string{}
		if flags.Changed("header-file") {
			fromFile, err := readHeaderFile(f.headerFile, stdin)
			if err != nil {
				return req, err
			}
			// An empty file is more likely a secret that failed to
			// render than a request to drop every header.
			if len(fromFile) == 0 {
				return req, fmt.Errorf("--header-file contains no headers; use --clear-headers to remove all saved headers")
			}
			headers = fromFile
		}
		fromEnv, err := parseHeaderEnv(f.headerEnv, lookupEnv)
		if err != nil {
			return req, err
		}
		for name, value := range fromEnv {
			if existing, dup := findHeader(headers, name); dup {
				return req, fmt.Errorf("header %q is set by both --header-file and --header-env", existing)
			}
			headers[name] = value
		}
		req.Headers = &headers
		changed = true
	}

	if !changed {
		return req, fmt.Errorf("nothing to change: pass at least one of --endpoint, --interval, " +
			"--temporality, --enable, --disable, --header-file, --header-env or --clear-headers")
	}
	return req, nil
}

// readHeaderFile opens path ("-" = stdin) and parses it with parseHeaderFile.
func readHeaderFile(path string, stdin io.Reader) (map[string]string, error) {
	if path == "-" {
		return parseHeaderFile(stdin, "--header-file (stdin)")
	}
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("--header-file must not be empty")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("--header-file: %w", err)
	}
	defer file.Close()
	return parseHeaderFile(file, "--header-file "+path)
}

// parseHeaderFile reads one "Name: value" header per line. Blank lines and
// lines starting with # are skipped; surrounding whitespace is trimmed.
// Errors name the line number (and the header name once it's known to be
// valid) but never echo a value or a malformed line, which may hold a
// secret.
func parseHeaderFile(r io.Reader, source string) (map[string]string, error) {
	headers := map[string]string{}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		if lineNo == 1 {
			line = strings.TrimPrefix(line, "\uFEFF")
		}
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			return nil, fmt.Errorf("%s line %d: expected \"Name: value\"", source, lineNo)
		}
		name := strings.TrimSpace(line[:colon])
		value := strings.TrimSpace(line[colon+1:])
		if err := checkHeader(name, value); err != nil {
			return nil, fmt.Errorf("%s line %d: %w", source, lineNo, err)
		}
		if existing, dup := findHeader(headers, name); dup {
			return nil, fmt.Errorf("%s line %d: header %q is listed twice", source, lineNo, existing)
		}
		headers[name] = value
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("%s line %d: %w", source, lineNo+1, err)
	}
	return headers, nil
}

// parseHeaderEnv resolves --header-env Name=ENV_VAR specs. Errors name the
// header (once valid) and the spec's position, never the right-hand side:
// a likely mistake is writing Name=$VAR, which makes the shell substitute
// the secret itself.
func parseHeaderEnv(specs []string, lookupEnv func(string) (string, bool)) (map[string]string, error) {
	headers := map[string]string{}
	for i, spec := range specs {
		eq := strings.IndexByte(spec, '=')
		if eq < 0 {
			return nil, fmt.Errorf("--header-env #%d: expected Name=ENV_VAR", i+1)
		}
		name := strings.TrimSpace(spec[:eq])
		envVar := strings.TrimSpace(spec[eq+1:])
		if !headerNameRE.MatchString(name) {
			return nil, fmt.Errorf("--header-env #%d: invalid header name (letters, digits and !#$%%&'*+.^_`|~- only)", i+1)
		}
		if !envVarNameRE.MatchString(envVar) {
			return nil, fmt.Errorf("--header-env %s: expected the name of an environment variable after '=' "+
				"(e.g. %s=OTLP_AUTH, not $OTLP_AUTH)", name, name)
		}
		value, ok := lookupEnv(envVar)
		value = strings.TrimSpace(value)
		if !ok || value == "" {
			// envVar isn't named either: it passes envVarNameRE even
			// when the shell has already substituted an alphanumeric key.
			return nil, fmt.Errorf("--header-env %s: the environment variable after '=' is not set or empty "+
				"(pass its name, e.g. %s=OTLP_AUTH, not $OTLP_AUTH)", name, name)
		}
		if err := checkHeader(name, value); err != nil {
			return nil, fmt.Errorf("--header-env %s: %w", name, err)
		}
		if existing, dup := findHeader(headers, name); dup {
			return nil, fmt.Errorf("--header-env: header %q is listed twice", existing)
		}
		headers[name] = value
	}
	return headers, nil
}

// checkHeader validates a header name and value without echoing either
// unless the name is already known to be a valid token.
func checkHeader(name, value string) error {
	if name == "" {
		return fmt.Errorf("missing header name")
	}
	if !headerNameRE.MatchString(name) {
		return fmt.Errorf("invalid header name (letters, digits and !#$%%&'*+.^_`|~- only)")
	}
	if value == "" {
		return fmt.Errorf("header %q has no value", name)
	}
	if err := validateHeaderValue(value); err != nil {
		return fmt.Errorf("header %q: %w", name, err)
	}
	return nil
}

// findHeader looks a header name up case-insensitively, as HTTP does.
func findHeader(headers map[string]string, name string) (string, bool) {
	for existing := range headers {
		if strings.EqualFold(existing, name) {
			return existing, true
		}
	}
	return "", false
}

func newMetricsExportTestCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "test",
		Short: "Send one test data point to the configured endpoint",
		Long: `Sends one trafficmorph.export.test gauge with the saved settings, whether export
is enabled or not, and reports what the endpoint said. Can take up to ~25
seconds against a slow endpoint; the call waits 40 s unless --timeout is given.
The server refuses a test less than 5 seconds after the previous one.

Exit codes:
  0   the endpoint accepted the data point
  1   the test failed, or any other error`,
		Args:        cobra.NoArgs,
		Annotations: authRequired(),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newMetricsExportClient()
			if err != nil {
				return err
			}
			ctx, cancel := metricsExportTestCtx(cmd)
			defer cancel()

			resp, err := c.TestMetricsExportWithResponse(ctx)
			if err != nil {
				return err
			}
			if resp.StatusCode() >= 400 {
				return errorFromResponse(resp.StatusCode(), resp.Body)
			}
			var result api.MetricsExportTestResult
			if err := json.Unmarshal(resp.Body, &result); err != nil {
				return fmt.Errorf("decode test result: %w", err)
			}
			if result.Success == nil {
				return fmt.Errorf("decode test result: response has no success field")
			}
			if config.JSON {
				if err := writeJSON(cmd.OutOrStdout(), result); err != nil {
					return err
				}
			} else if *result.Success {
				fmt.Fprintln(cmd.OutOrStdout(), "Test data point accepted by the endpoint.")
			}
			if !*result.Success {
				reason := formatStrPtr(result.Error)
				if reason == "" {
					reason = "unknown error"
				}
				return &exitCodeError{code: 1, msg: "test export failed: " + reason}
			}
			return nil
		},
	}
}

// metricsExportTestCtx uses --timeout when it was given explicitly and
// metricsExportTestTimeout otherwise.
func metricsExportTestCtx(cmd *cobra.Command) (context.Context, context.CancelFunc) {
	if cmd.Flags().Changed("timeout") {
		return shortCtx()
	}
	return context.WithTimeout(context.Background(), metricsExportTestTimeout)
}

func newMetricsExportDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:         "delete",
		Short:       "Delete the metrics export settings, including all headers",
		Long:        "Removes the endpoint and headers. Runs already in progress finish their export.",
		Args:        cobra.NoArgs,
		Annotations: authRequired(),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newMetricsExportClient()
			if err != nil {
				return err
			}
			ctx, cancel := shortCtx()
			defer cancel()

			resp, err := c.DeleteMetricsExportWithResponse(ctx)
			if err != nil {
				return err
			}
			if resp.StatusCode() >= 400 {
				return errorFromResponse(resp.StatusCode(), resp.Body)
			}
			if config.JSON {
				return writeJSON(cmd.OutOrStdout(), map[string]bool{"deleted": true})
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Metrics export settings deleted.")
			return nil
		},
	}
}

// printMetricsExportConfig renders the settings as an aligned key/value list.
func printMetricsExportConfig(out io.Writer, cfg api.MetricsExportConfig) error {
	tw := newTabWriter(out)
	allowed := "yes"
	if cfg.Allowed != nil && !*cfg.Allowed {
		allowed = "no (the plan doesn't include metrics export; saved settings are unused)"
	}
	if cfg.Configured == nil || !*cfg.Configured {
		fmt.Fprintln(tw, "Configured:\tno")
		fmt.Fprintf(tw, "Allowed:\t%s\n", allowed)
		if err := tw.Flush(); err != nil {
			return err
		}
		if cfg.Allowed == nil || *cfg.Allowed {
			fmt.Fprintln(out, "Set it up with: tm metrics-export set --endpoint <url>")
		}
		return nil
	}

	headers := "(none)"
	if cfg.HeaderNames != nil && len(*cfg.HeaderNames) > 0 {
		headers = strings.Join(*cfg.HeaderNames, ", ")
	}
	interval := ""
	if cfg.IntervalSeconds != nil {
		interval = fmt.Sprintf("%ds", *cfg.IntervalSeconds)
	}
	temporality := ""
	if cfg.Temporality != nil {
		temporality = string(*cfg.Temporality)
	}
	fmt.Fprintf(tw, "Endpoint:\t%s\n", formatStrPtr(cfg.Endpoint))
	fmt.Fprintf(tw, "Headers:\t%s\n", headers)
	fmt.Fprintf(tw, "Interval:\t%s\n", interval)
	fmt.Fprintf(tw, "Temporality:\t%s\n", temporality)
	fmt.Fprintf(tw, "Enabled:\t%s\n", formatYesNo(cfg.Enabled))
	fmt.Fprintf(tw, "Allowed:\t%s\n", allowed)
	if cfg.Status == nil {
		fmt.Fprintln(tw, "Status:\tno exports since the server started")
	} else {
		state := ""
		if cfg.Status.State != nil {
			state = string(*cfg.Status.State)
		}
		if detail := formatStrPtr(cfg.Status.Detail); detail != "" {
			state += " (" + detail + ")"
		}
		lastSuccess := formatTimePtr(cfg.Status.LastSuccessAt)
		if lastSuccess == "" {
			lastSuccess = "-"
		}
		fmt.Fprintf(tw, "Status:\t%s\n", state)
		fmt.Fprintf(tw, "Last success:\t%s\n", lastSuccess)
	}
	return tw.Flush()
}

func formatYesNo(p *bool) string {
	switch {
	case p == nil:
		return ""
	case *p:
		return "yes"
	default:
		return "no"
	}
}

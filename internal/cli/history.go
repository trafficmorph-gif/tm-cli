package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/trafficmorph-gif/tm-cli/internal/api"
)

func newHistoryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "history",
		Short: "Fetch past runs and their auto-comparison verdicts",
	}
	cmd.AddCommand(newHistoryGetCmd())
	cmd.AddCommand(newHistoryRequestsCmd())
	return cmd
}

func newHistoryGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:         "get <run-id>",
		Short:       "Fetch a single run's full detail (the CI post-run inspection endpoint)",
		Args:        cobra.ExactArgs(1),
		Annotations: authRequired(),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseInt64(args[0])
			if err != nil {
				return fmt.Errorf("invalid run id %q: %w", args[0], err)
			}

			c, err := api.NewClientWithResponses(config.BaseURL,
				api.WithRequestEditorFn(apiKeyRequestEditor(config.APIKey)))
			if err != nil {
				return err
			}
			ctx, cancel := shortCtx()
			defer cancel()

			resp, err := c.GetHistoryItemWithResponse(ctx, id)
			if err != nil {
				return err
			}
			if resp.StatusCode() >= 400 {
				return errorFromResponse(resp.StatusCode(), resp.Body)
			}

			// Run detail is structurally Map<String,Object> on the
			// server (the controller assembles a LinkedHashMap with
			// ~25 fields). Decoding into a Go map preserves field
			// order from the server while letting us pretty-print
			// without binding to a brittle struct.
			var detail map[string]interface{}
			if err := json.Unmarshal(resp.Body, &detail); err != nil {
				return fmt.Errorf("decode run detail: %w", err)
			}
			// Always emit JSON for history detail — the response is
			// ~20 fields including arrays / nested objects, no
			// reasonable table form.
			return writeJSON(cmd.OutOrStdout(), detail)
		},
	}
}

func newHistoryRequestsCmd() *cobra.Command {
	var format, output string
	var failed bool
	var limit int32
	cmd := &cobra.Command{
		Use:   "requests <run-id>",
		Short: "Download a run's requests one by one, as CSV or JSON lines",
		Long: `Download the requests a run kept one by one, its follow-ups included: time,
status, error, latency by phase, bytes and failed checks.

Only runs of a profile with httpOptions.requestLog keep them. A run with more
requests than that keeps a sample in which failed ones have a larger share, so
take rates and percentiles from "tm history get".`,
		Example: `  tm history requests 1234 --failed
  tm history requests 1234 --format csv -o requests.csv`,
		Args:        cobra.ExactArgs(1),
		Annotations: authRequired(),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseInt64(args[0])
			if err != nil {
				return fmt.Errorf("invalid run id %q: %w", args[0], err)
			}
			params := &api.GetRunRequestsParams{}
			as := api.GetRunRequestsParamsFormat(format)
			if !as.Valid() {
				return fmt.Errorf("--format must be csv or jsonl, got %q", format)
			}
			params.Format = &as
			if failed {
				params.Failed = &failed
			}
			if cmd.Flags().Changed("limit") {
				if limit < 1 {
					return fmt.Errorf("--limit must be at least 1, got %d", limit)
				}
				params.Limit = &limit
			}

			c, err := api.NewClient(config.BaseURL,
				api.WithRequestEditorFn(apiKeyRequestEditor(config.APIKey)))
			if err != nil {
				return err
			}
			ctx, cancel := shortCtx()
			defer cancel()
			resp, err := c.GetRunRequests(ctx, id, params)
			if err != nil {
				return err
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				if resp.StatusCode == http.StatusNotFound {
					return fmt.Errorf("this server has no request downloads yet; update it (%w)",
						errorFromResponse(resp.StatusCode, body))
				}
				return errorFromResponse(resp.StatusCode, body)
			}
			if output == "" || output == "-" {
				_, err = io.Copy(cmd.OutOrStdout(), resp.Body)
				return err
			}
			return saveTo(output, resp.Body)
		},
	}
	cmd.Flags().StringVar(&format, "format", "jsonl", "csv or jsonl (one JSON object per line)")
	cmd.Flags().BoolVar(&failed, "failed", false, "Only failed requests: not a 2xx, or with a check that didn't pass")
	cmd.Flags().Int32Var(&limit, "limit", 0, "The most requests to download, the oldest first (default all)")
	cmd.Flags().StringVarP(&output, "output", "o", "", "File to write to instead of standard output")
	return cmd
}

// saveTo writes body to the file at path once all of it is there: a download
// that breaks off leaves neither half a file nor a changed one.
func saveTo(path string, body io.Reader) error {
	// Into a file as it is, such as a device or through a symbolic link.
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
		if err != nil {
			return err
		}
		_, err = io.Copy(file, body)
		return errors.Join(err, file.Close())
	}
	part, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, err = io.Copy(part, body)
	if err = errors.Join(err, part.Chmod(0o644), part.Close()); err == nil {
		err = os.Rename(part.Name(), path)
	}
	if err != nil {
		_ = os.Remove(part.Name())
	}
	return err
}

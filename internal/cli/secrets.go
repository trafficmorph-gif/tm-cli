package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/trafficmorph-gif/tm-cli/internal/api"
)

var secretNamePattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`)

func newSecretsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "secrets",
		Short: "Manage the passwords, keys and tokens that profiles use by name",
		Long: `Secrets belong to the account and are stored encrypted. No command or API call
returns a value once it is set. Any of the account's profiles uses one by its name:

  secrets.get('api-key')    in a response, init or cleanup script
  $$secret.api-key$$        in a request header or the body

A run reads the secrets it names when it starts.`,
	}
	cmd.AddCommand(newSecretsListCmd())
	cmd.AddCommand(newSecretsSetCmd())
	cmd.AddCommand(newSecretsDeleteCmd())
	return cmd
}

func newSecretsClient() (*api.ClientWithResponses, error) {
	return api.NewClientWithResponses(config.BaseURL,
		api.WithRequestEditorFn(apiKeyRequestEditor(config.APIKey)))
}

func newSecretsListCmd() *cobra.Command {
	return &cobra.Command{
		Use:         "list",
		Short:       "List the names of the account's secrets",
		Args:        cobra.NoArgs,
		Annotations: authRequired(),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newSecretsClient()
			if err != nil {
				return err
			}
			ctx, cancel := shortCtx()
			defer cancel()

			resp, err := c.ListSecretsWithResponse(ctx)
			if err != nil {
				return err
			}
			if resp.StatusCode() >= 400 {
				return errorFromResponse(resp.StatusCode(), resp.Body)
			}
			var secrets []api.SecretInfo
			if err := json.Unmarshal(resp.Body, &secrets); err != nil {
				return fmt.Errorf("decode secrets: %w", err)
			}
			if config.JSON {
				return writeJSON(cmd.OutOrStdout(), secrets)
			}
			tw := newTabWriter(cmd.OutOrStdout())
			fmt.Fprintln(tw, "NAME\tUPDATED")
			for _, s := range secrets {
				fmt.Fprintf(tw, "%s\t%s\n", formatStrPtr(s.Name), formatTimePtr(s.UpdatedAt))
			}
			return tw.Flush()
		},
	}
}

func newSecretsSetCmd() *cobra.Command {
	var file, fromEnv string
	cmd := &cobra.Command{
		Use:   "set <name>",
		Short: "Add a secret, or replace its value",
		Long: `Reads the value from standard input, a file or an environment variable. It isn't
taken as an argument: arguments show in the process list and the shell's history.

One line break at the end of the value is left out, as echo and most editors add
it. Runs in progress keep the old value.`,
		Example: `  tm secrets set api-key < key.txt
  tm secrets set signing-key --file private.pem
  tm secrets set api-key --from-env PARTNER_API_KEY`,
		Args:        secretSetArgs,
		Annotations: authRequired(),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := secretName(args[0])
			if err != nil {
				return err
			}
			value, err := readSecret(file, fromEnv, cmd.InOrStdin(), cmd.ErrOrStderr(), os.LookupEnv)
			if err != nil {
				return err
			}
			c, err := newSecretsClient()
			if err != nil {
				return err
			}
			ctx, cancel := shortCtx()
			defer cancel()

			resp, err := c.PutSecretWithResponse(ctx, name, api.SecretRequest{Value: value})
			if err != nil {
				return err
			}
			if resp.StatusCode() >= 400 {
				return errorFromResponse(resp.StatusCode(), resp.Body)
			}
			var info api.SecretInfo
			if err := json.Unmarshal(resp.Body, &info); err != nil {
				return fmt.Errorf("decode stored secret: %w", err)
			}
			if config.JSON {
				return writeJSON(cmd.OutOrStdout(), info)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Stored %s\n", name)
			return nil
		},
	}
	cmd.Flags().StringVar(&file, "file", "", `Read the value from this file ("-" for standard input)`)
	cmd.Flags().StringVar(&fromEnv, "from-env", "", "Read the value from this environment variable")
	cmd.MarkFlagsMutuallyExclusive("file", "from-env")
	return cmd
}

// secretSetArgs is cobra.ExactArgs(1) that doesn't leave someone who typed the
// value too wondering, and doesn't repeat it.
func secretSetArgs(_ *cobra.Command, args []string) error {
	if len(args) > 1 {
		return fmt.Errorf("the value can't be an argument: it would show in the process list and the shell's history. " +
			"Pass it on standard input, or with --file or --from-env")
	}
	if len(args) == 0 {
		return fmt.Errorf("the name of the secret is missing")
	}
	return nil
}

// readSecret gives the value without a byte order mark and the one line break
// that ends a file or what echo prints. Its errors never quote the value.
func readSecret(file, fromEnv string, stdin io.Reader, stderr io.Writer,
	lookupEnv func(string) (string, bool)) (string, error) {
	var value string
	switch {
	case fromEnv != "":
		found, ok := lookupEnv(fromEnv)
		if !ok {
			return "", fmt.Errorf("--from-env: %s isn't set", fromEnv)
		}
		value = found
	case file != "" && file != "-":
		data, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("--file: %w", err)
		}
		value = string(data)
	default:
		if f, ok := stdin.(*os.File); ok {
			if info, err := f.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
				fmt.Fprintln(stderr, "Reading the value from standard input; it shows as you type. End with Ctrl-D.")
			}
		}
		data, err := io.ReadAll(stdin)
		if err != nil {
			return "", fmt.Errorf("standard input: %w", err)
		}
		value = string(data)
	}
	value = strings.TrimPrefix(value, "\uFEFF")
	if !utf8.ValidString(value) {
		// JSON would carry other bytes in place of those, and nobody could see it.
		return "", fmt.Errorf("the value isn't UTF-8 text. Encode it, as base64 say, and store that")
	}
	value = strings.TrimSuffix(strings.TrimSuffix(value, "\n"), "\r")
	if strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("the value is empty")
	}
	return value, nil
}

func secretName(name string) (string, error) {
	if !secretNamePattern.MatchString(name) {
		// Not quoted: it may be the value, typed in the wrong place.
		return "", fmt.Errorf("a secret's name is 1-64 letters, digits, '_', '.' and '-', starting with a letter, digit or '_'")
	}
	return name, nil
}

func newSecretsDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:         "delete <name>",
		Short:       "Delete a secret; refused while a profile or a module uses it",
		Args:        cobra.ExactArgs(1),
		Annotations: authRequired(),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := secretName(args[0])
			if err != nil {
				return err
			}
			c, err := newSecretsClient()
			if err != nil {
				return err
			}
			ctx, cancel := shortCtx()
			defer cancel()

			resp, err := c.DeleteSecretWithResponse(ctx, name)
			if err != nil {
				return err
			}
			if resp.StatusCode() >= 400 {
				return errorFromResponse(resp.StatusCode(), resp.Body)
			}
			if config.JSON {
				return writeJSON(cmd.OutOrStdout(), map[string]any{"name": name, "deleted": true})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Deleted %s\n", name)
			return nil
		},
	}
}

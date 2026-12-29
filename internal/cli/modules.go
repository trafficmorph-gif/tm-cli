package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/trafficmorph-gif/tm-cli/internal/api"
)

func newModulesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "modules",
		Short: "Manage the JavaScript modules that profiles' scripts import",
		Long: `Script modules belong to the account. The response, init and cleanup scripts of
any of its profiles import one by its name:

  import { login } from 'helpers';

A run uses the modules as they are when it starts.`,
	}
	cmd.AddCommand(newModulesListCmd())
	cmd.AddCommand(newModulesGetCmd())
	cmd.AddCommand(newModulesPushCmd())
	cmd.AddCommand(newModulesDeleteCmd())
	return cmd
}

func newModulesClient() (*api.ClientWithResponses, error) {
	return api.NewClientWithResponses(config.BaseURL,
		api.WithRequestEditorFn(apiKeyRequestEditor(config.APIKey)))
}

func newModulesListCmd() *cobra.Command {
	return &cobra.Command{
		Use:         "list",
		Short:       "List the account's script modules",
		Args:        cobra.NoArgs,
		Annotations: authRequired(),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newModulesClient()
			if err != nil {
				return err
			}
			ctx, cancel := shortCtx()
			defer cancel()

			resp, err := c.ListScriptModulesWithResponse(ctx)
			if err != nil {
				return err
			}
			if resp.StatusCode() >= 400 {
				return errorFromResponse(resp.StatusCode(), resp.Body)
			}
			var modules []api.ScriptModuleInfo
			if err := json.Unmarshal(resp.Body, &modules); err != nil {
				return fmt.Errorf("decode script modules: %w", err)
			}
			if config.JSON {
				return writeJSON(cmd.OutOrStdout(), modules)
			}
			tw := newTabWriter(cmd.OutOrStdout())
			fmt.Fprintln(tw, "NAME\tBYTES\tUPDATED")
			for _, m := range modules {
				fmt.Fprintf(tw, "%s\t%s\t%s\n", formatStrPtr(m.Name), formatInt64Ptr(m.Size), formatTimePtr(m.UpdatedAt))
			}
			return tw.Flush()
		},
	}
}

func newModulesGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:         "get <name>",
		Short:       "Print a module's source",
		Example:     "  tm modules get helpers > helpers.js",
		Args:        cobra.ExactArgs(1),
		Annotations: authRequired(),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := moduleName(args[0])
			if err != nil {
				return err
			}
			c, err := newModulesClient()
			if err != nil {
				return err
			}
			ctx, cancel := shortCtx()
			defer cancel()

			resp, err := c.GetScriptModuleWithResponse(ctx, name)
			if err != nil {
				return err
			}
			if resp.StatusCode() >= 400 {
				return errorFromResponse(resp.StatusCode(), resp.Body)
			}
			var module api.ScriptModuleDetails
			if err := json.Unmarshal(resp.Body, &module); err != nil {
				return fmt.Errorf("decode script module: %w", err)
			}
			if config.JSON {
				return writeJSON(cmd.OutOrStdout(), module)
			}
			_, err = io.WriteString(cmd.OutOrStdout(), formatStrPtr(module.Source))
			return err
		},
	}
}

func newModulesPushCmd() *cobra.Command {
	var name string
	cmd := &cobra.Command{
		Use:   "push <file>...",
		Short: "Add modules from files, replacing those of the same name",
		Long: `Stores each file as a module named after it, without .js: helpers.js is imported
as 'helpers'. A module of that name is replaced. A file can be an ES module or a
CommonJS or UMD build of a library, up to 512 KB.

Modules can import each other, in any order of pushing: whether everything a
script imports is there is checked when a run starts.

Files are stored one by one. If one is refused, those before it stay stored.`,
		Example: `  tm modules push helpers.js urls.js
  cat build/bundle.js | tm modules push - --name helpers`,
		Args:        cobra.MinimumNArgs(1),
		Annotations: authRequired(),
		RunE: func(cmd *cobra.Command, args []string) error {
			sources, err := readModules(args, name, cmd.InOrStdin())
			if err != nil {
				return err
			}
			c, err := newModulesClient()
			if err != nil {
				return err
			}
			stored := make([]api.ScriptModuleInfo, 0, len(sources))
			for _, s := range sources {
				info, err := pushModule(c, s)
				if err != nil {
					return fmt.Errorf("%s: %w", s.name, err)
				}
				stored = append(stored, info)
				if !config.JSON {
					fmt.Fprintf(cmd.OutOrStdout(), "Stored %s (%s bytes)\n", s.name, formatInt64Ptr(info.Size))
				}
			}
			if config.JSON {
				return writeJSON(cmd.OutOrStdout(), stored)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "Name for the module instead of the file's; for a single file or stdin")
	return cmd
}

type moduleSource struct {
	name   string
	source string
}

// readModules reads every file before the first one is sent, so that a wrong
// path changes nothing on the server.
func readModules(paths []string, name string, stdin io.Reader) ([]moduleSource, error) {
	if name != "" && len(paths) > 1 {
		return nil, fmt.Errorf("--name is for a single file")
	}
	seen := map[string]string{}
	modules := make([]moduleSource, 0, len(paths))
	for _, path := range paths {
		as := name
		if as == "" {
			if path == "-" {
				return nil, fmt.Errorf("a module read from standard input needs a --name")
			}
			as = filepath.Base(path)
		}
		as, err := moduleName(as)
		if err != nil {
			return nil, err
		}
		if before, taken := seen[as]; taken {
			return nil, fmt.Errorf("%s and %s would both be the module %s", before, path, as)
		}
		seen[as] = path
		var source []byte
		if path == "-" {
			source, err = io.ReadAll(stdin)
		} else {
			source, err = os.ReadFile(path)
		}
		if err != nil {
			return nil, err
		}
		modules = append(modules, moduleSource{name: as, source: strings.TrimPrefix(string(source), "\uFEFF")})
	}
	return modules, nil
}

// moduleName is how the server names a module: helpers for helpers.js.
func moduleName(name string) (string, error) {
	name = strings.TrimSuffix(name, ".js")
	if strings.Trim(name, ".") == "" || strings.ContainsAny(name, "/\\") {
		return "", fmt.Errorf("a module's name is letters, digits, '_', '.' and '-', got %q", name)
	}
	return name, nil
}

func pushModule(c *api.ClientWithResponses, module moduleSource) (api.ScriptModuleInfo, error) {
	var info api.ScriptModuleInfo
	ctx, cancel := shortCtx()
	defer cancel()
	resp, err := c.PutScriptModuleWithResponse(ctx, module.name, api.ScriptModuleRequest{Source: module.source})
	if err != nil {
		return info, err
	}
	if resp.StatusCode() >= 400 {
		return info, errorFromResponse(resp.StatusCode(), resp.Body)
	}
	if err := json.Unmarshal(resp.Body, &info); err != nil {
		return info, fmt.Errorf("decode stored script module: %w", err)
	}
	return info, nil
}

func newModulesDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:         "delete <name>",
		Short:       "Delete a module; refused while a script or another module imports it",
		Args:        cobra.ExactArgs(1),
		Annotations: authRequired(),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := moduleName(args[0])
			if err != nil {
				return err
			}
			c, err := newModulesClient()
			if err != nil {
				return err
			}
			ctx, cancel := shortCtx()
			defer cancel()

			resp, err := c.DeleteScriptModuleWithResponse(ctx, name)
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

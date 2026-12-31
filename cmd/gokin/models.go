package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"gokin/internal/client"
	"gokin/internal/config"
	"gokin/internal/format"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

type catalogEntry struct {
	Provider    string `json:"provider"`
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Default     bool   `json:"default"`
	Legacy      bool   `json:"legacy"`
	MaxContext  int    `json:"max_context_tokens,omitempty"`
	Effort      bool   `json:"supports_effort"`
}

func modelCatalog(filter string) []catalogEntry {
	var entries []catalogEntry
	for _, m := range client.AvailableModels {
		if filter != "" && m.Provider != filter {
			continue
		}
		p := config.GetProvider(m.Provider)
		entry := catalogEntry{
			Provider: m.Provider, ID: m.ID, Name: m.Name, Description: m.Description,
			Default: m.ID == p.DefaultModel, Legacy: m.Legacy, Effort: config.SupportsReasoningEffort(m.Provider, m.ID),
		}
		// Local context limits depend on the installed model and server.
		if m.Provider != "ollama" {
			entry.MaxContext = client.GetModelProfile(m.ID).ContextWindow
		}
		entries = append(entries, entry)
	}
	return entries
}

// Only the selected Ollama endpoint can answer /api/tags.
func installedOllamaModels(ctx context.Context, path, endpoint string) ([]catalogEntry, error) {
	cfg, err := loadConfiguredConfig(path)
	if err != nil {
		return nil, err
	}
	p := config.GetProvider("ollama")
	cfg.SelectProvider(p)
	if err := applyRuntimeBaseURLOverride(cfg, endpoint); err != nil {
		return nil, err
	}
	tags, err := client.InstalledOllamaModels(ctx, cfg)
	if err != nil {
		return nil, err
	}
	entries := make([]catalogEntry, 0, len(tags))
	for _, tag := range tags {
		entries = append(entries, catalogEntry{
			Provider: "ollama", ID: tag, Name: tag, Description: "Installed", Default: tag == p.DefaultModel,
		})
	}
	return entries, nil
}

// renderTerminalCatalog keeps model IDs and subscription details legible in
// a terminal. Piped output retains the tabular format and JSON stays stable.
func renderTerminalCatalog(out io.Writer, entries []catalogEntry, width int) error {
	var sb strings.Builder
	var last string
	for _, e := range entries {
		if e.Provider != last {
			if last != "" {
				sb.WriteByte('\n')
			}
			fmt.Fprintf(&sb, "%s\n", config.GetProvider(e.Provider).DisplayName)
			last = e.Provider
		}
		id := e.ID
		if e.Default {
			id += " (default)"
		}
		fmt.Fprintln(&sb, format.ModelRow(id, e.Description, width))
	}
	if len(entries) > 0 && entries[0].Provider == "ollama" {
		sb.WriteString("\nRun   gokin --provider ollama --model <tag>\nSave  gokin models use --provider ollama <tag>\n")
	} else {
		sb.WriteString("\nRun   gokin --model <id>\nSave  gokin models use <id>\n")
	}
	_, err := io.WriteString(out, sb.String())
	return err
}

func newModelsCmd() *cobra.Command {
	var asJSON, installed bool
	cmd := &cobra.Command{
		Use:       "models [provider]",
		Short:     "List built-in model IDs and plan requirements offline",
		Long:      "Show the built-in model catalog without credentials or network access. Context limits are model maxima. Actual access depends on your plan. Use --installed to query the configured Ollama server.",
		Example:   "  gokin models\n  gokin models kimi --json\n  gokin models ollama --installed\n  gokin models use k3.1-pro\n  gokin --model k3.1-pro --effort high",
		Args:      cobra.MaximumNArgs(1),
		ValidArgs: config.ProviderNames(),
		RunE: func(cmd *cobra.Command, args []string) error {
			filter := strings.ToLower(strings.TrimSpace(provider))
			if len(args) == 1 {
				name := strings.ToLower(strings.TrimSpace(args[0]))
				if filter != "" && filter != name {
					return fmt.Errorf("provider %q conflicts with --provider %q", name, filter)
				}
				filter = name
			}
			if filter != "" && config.GetProvider(filter) == nil {
				return fmt.Errorf("unknown provider %q (supported: %s)", filter, strings.Join(config.ProviderNames(), ", "))
			}
			var entries []catalogEntry
			if installed {
				if filter != "" && filter != "ollama" {
					return fmt.Errorf("--installed is only available for Ollama")
				}
				var err error
				entries, err = installedOllamaModels(cmd.Context(), cfgFile, baseURL)
				if err != nil {
					return err
				}
			} else {
				entries = modelCatalog(filter)
			}
			out := cmd.OutOrStdout()
			if asJSON || outputFormat == "json" {
				return json.NewEncoder(out).Encode(entries)
			}
			if len(entries) == 0 {
				_, err := fmt.Fprintln(out, "No models installed. Pull a model with ollama pull <tag>.")
				return err
			}
			if f, ok := out.(*os.File); ok {
				if width, _, err := term.GetSize(int(f.Fd())); err == nil && width > 0 {
					return renderTerminalCatalog(out, entries, width)
				}
			}
			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "PROVIDER\tMODEL ID\tDEFAULT\tDETAILS")
			for _, e := range entries {
				marker := ""
				if e.Default {
					marker = "*"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", e.Provider, e.ID, marker, e.Description)
			}
			if err := w.Flush(); err != nil {
				return err
			}
			if installed || filter == "ollama" {
				_, err := fmt.Fprintln(out, "\nUse gokin --provider ollama --model <tag> or gokin models use --provider ollama <tag>.")
				return err
			}
			_, err := fmt.Fprintln(out, "\nRun once with gokin --model <id> or save with gokin models use <id>. For local tags add --provider ollama.")
			return err
		},
	}
	cmd.Flags().BoolVar(&installed, "installed", false, "query installed model tags on the Ollama server")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the catalog as JSON")
	use := &cobra.Command{
		Use:               "use <model-id>",
		Short:             "Save the default provider and model without changing credentials",
		Example:           "  gokin models use k3.1-pro\n  gokin models use k3.1-pro --context-window 262144\n  gokin models use glm-5.4\n  gokin models use --provider ollama qwen3:8b",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeModelIDs,
		RunE: func(cmd *cobra.Command, args []string) error {
			selected := strings.ToLower(strings.TrimSpace(provider))
			id := strings.TrimSpace(args[0])
			if selected != "ollama" {
				info, ok := client.GetModelInfo(strings.ToLower(id))
				if !ok || info.Provider == "ollama" {
					return fmt.Errorf("unknown model %q. See gokin models or use --provider ollama for a local tag", id)
				}
				if selected != "" && selected != info.Provider {
					return fmt.Errorf("model %q belongs to %s, incompatible with --provider %s", id, info.Provider, selected)
				}
				selected, id = info.Provider, info.ID
			}
			var window *int
			if cmd.Flags().Changed("context-window") {
				window = &contextWindow
			}
			path, err := config.SaveModelSelection(cfgFile, selected, id, window)
			if err != nil {
				return fmt.Errorf("save model: %w", err)
			}
			details := ""
			if window != nil {
				details = fmt.Sprintf(" (context window %d tokens)", *window)
				if *window == 0 {
					details = " (model-specific context limit removed)"
				}
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Saved %s / %s%s in %s\n", selected, id, details, path)
			return err
		},
	}
	cmd.AddCommand(use)
	return cmd
}

func completeModelIDs(_ *cobra.Command, _ []string, _ string) ([]string, cobra.ShellCompDirective) {
	var ids []string
	for _, m := range modelCatalog(strings.ToLower(provider)) {
		ids = append(ids, m.ID+"\t"+m.Name)
	}
	return ids, cobra.ShellCompDirectiveNoFileComp
}

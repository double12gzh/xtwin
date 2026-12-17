package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/cli/render"
	"github.com/double12gzh/xtwin/pkg/version"
)

const (
	helpCommandName   = "help"
	helpAllFlagName   = "help-all"
	helpAllFlagUsage  = "Show all top-level commands including governance & maintenance commands"
	conciseHelpFooter = "Run 'xtwin --help-all' to see all commands across all groups."
)

// conciseHelpCommands lists the core and primary workflow commands shown by default on `xtwin --help`.
var conciseHelpCommands = map[string]bool{
	"init":      true,
	"onboard":   true,
	"doctor":    true,
	"chat":      true,
	"serve":     true,
	"web":       true,
	"hub":       true,
	"service":   true,
	"workspace": true,
	"task":      true,
	"approval":  true,
	"kb":        true,
}

func (a *app) configureRootHelp(root *cobra.Command) {
	var helpAll bool
	root.Flags().BoolVar(&helpAll, helpAllFlagName, false, helpAllFlagUsage)

	defaultHelp := root.HelpFunc()
	root.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		if cmd == root {
			out := cmd.OutOrStdout()
			if a.shouldShowBanner(cmd, out) {
				isTTY := isWriterTTY(out)
				banner := render.WelcomeBanner(render.BannerOptions{
					Version:   version.Get(),
					Color:     render.ShouldUseColor(a.noColor, isTTY),
					TrueColor: render.ShouldUseTrueColor(a.noColor, isTTY),
					TipIndex:  -1,
				})
				_, _ = io.WriteString(out, banner)
			}
			if !helpAll && !hasHelpAllArg(args) {
				renderConciseRootHelp(out, root)
				return
			}
		}
		defaultHelp(cmd, args)
	})
	root.SetHelpCommand(a.newHelpCmd(root, &helpAll))
	root.InitDefaultHelpFlag()
}

func (a *app) newHelpCmd(root *cobra.Command, helpAll *bool) *cobra.Command {
	var showAll bool
	helpCmd := &cobra.Command{
		Use:   "help [command]",
		Short: "Help about any command",
		Long: `Help provides help for any command in the application.
Simply type xtwin help [path to command] for full details.`,
		ValidArgsFunction: func(c *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			var completions []string
			cmd, _, err := c.Root().Find(args)
			if err != nil {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			if cmd == nil {
				cmd = c.Root()
			}
			for _, subCmd := range cmd.Commands() {
				if subCmd.IsAvailableCommand() || subCmd.Name() == helpCommandName {
					if strings.HasPrefix(subCmd.Name(), toComplete) {
						completions = append(completions, fmt.Sprintf("%s\t%s", subCmd.Name(), subCmd.Short))
					}
				}
			}
			return completions, cobra.ShellCompDirectiveNoFileComp
		},
		Run: func(c *cobra.Command, args []string) {
			cmd, _, err := c.Root().Find(args)
			if cmd == nil || err != nil {
				c.Printf("Unknown help topic %#q\n", args)
				_ = c.Root().Usage()
				return
			}
			if cmd == root && showAll {
				prev := *helpAll
				*helpAll = true
				defer func() { *helpAll = prev }()
			}
			cmd.InitDefaultHelpFlag()
			cmd.InitDefaultVersionFlag()
			_ = cmd.Help()
		},
	}
	helpCmd.Flags().BoolVar(&showAll, "all", false, helpAllFlagUsage)
	return helpCmd
}

func hasHelpAllArg(args []string) bool {
	for _, arg := range args {
		if arg == "--"+helpAllFlagName || arg == "--"+helpAllFlagName+"=true" {
			return true
		}
	}
	return false
}

func renderConciseRootHelp(out io.Writer, root *cobra.Command) {
	var b strings.Builder

	desc := strings.TrimSpace(root.Long)
	if desc == "" {
		desc = strings.TrimSpace(root.Short)
	}
	if desc != "" {
		b.WriteString(desc)
		b.WriteString("\n\n")
	}

	b.WriteString("Usage:\n")
	fmt.Fprintf(&b, "  %s [command]\n", root.CommandPath())

	pad := root.NamePadding()
	cmds := root.Commands()
	for _, grp := range root.Groups() {
		var matched []*cobra.Command
		for _, sub := range cmds {
			if sub.GroupID == grp.ID && sub.IsAvailableCommand() && conciseHelpCommands[sub.Name()] {
				matched = append(matched, sub)
			}
		}
		if len(matched) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n%s\n", grp.Title)
		for _, sub := range matched {
			fmt.Fprintf(&b, "  %-*s %s\n", pad, sub.Name(), sub.Short)
		}
	}

	if root.HasAvailableLocalFlags() {
		b.WriteString("\nFlags:\n")
		b.WriteString(strings.TrimRight(root.LocalFlags().FlagUsages(), "\n"))
		b.WriteString("\n")
	}

	b.WriteString("\n")
	b.WriteString(conciseHelpFooter)
	b.WriteString("\n")
	fmt.Fprintf(&b, "Use %q for more information about a command.\n", root.CommandPath()+" [command] --help")

	_, _ = io.WriteString(out, b.String())
}

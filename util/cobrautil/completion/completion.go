package completion

import (
	"strings"

	"github.com/docker/buildx/bake"
	"github.com/docker/buildx/builder"
	"github.com/docker/buildx/store/storeutil"
	"github.com/docker/cli/cli/command"
	"github.com/spf13/cobra"
)

func BakeTargets(files []string) cobra.CompletionFunc {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		f, err := bake.ReadLocalFiles(files, nil, nil)
		if err != nil {
			return nil, cobra.ShellCompDirectiveError
		}
		tgts, err := bake.ListTargets(f)
		if err != nil {
			return nil, cobra.ShellCompDirectiveError
		}
		var filtered []string
		if toComplete == "" {
			return tgts, cobra.ShellCompDirectiveNoFileComp
		}
		for _, tgt := range tgts {
			if strings.HasPrefix(tgt, toComplete) {
				filtered = append(filtered, tgt)
			}
		}
		return filtered, cobra.ShellCompDirectiveNoFileComp
	}
}

func BuilderNames(dockerCli command.Cli) cobra.CompletionFunc {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		txn, release, err := storeutil.GetStore(dockerCli)
		if err != nil {
			return nil, cobra.ShellCompDirectiveError
		}
		defer release()
		builders, err := builder.GetBuilders(dockerCli, txn)
		if err != nil {
			return nil, cobra.ShellCompDirectiveError
		}
		var filtered []string
		for _, b := range builders {
			if toComplete == "" || strings.HasPrefix(b.Name, toComplete) {
				filtered = append(filtered, b.Name)
			}
		}
		return filtered, cobra.ShellCompDirectiveNoFileComp
	}
}

// ------------------------------------------------------------------------------------------------
// Code below is taken from https://github.com/docker/cli/tree/v29.10.2/cli/command/completion
// ------------------------------------------------------------------------------------------------

// FileNames is a convenience function to use [cobra.ShellCompDirectiveDefault],
// which indicates to let the shell perform its default behavior after
// completions have been provided.
func FileNames() cobra.CompletionFunc {
	return func(_ *cobra.Command, _ []string, _ string) ([]string, cobra.ShellCompDirective) {
		return nil, cobra.ShellCompDirectiveDefault
	}
}

package history

import (
	"context"
	"os"
	"path/filepath"

	"github.com/docker/buildx/util/desktop/bundle"
	"github.com/docker/cli/cli/command"
	"github.com/pkg/errors"
	"github.com/spf13/cobra"
)

type mergeOptions struct {
	files  []string
	output string
}

func runMerge(ctx context.Context, dockerCli command.Cli, opts mergeOptions) error {
	if opts.output == "" {
		if dockerCli.Out().IsTerminal() {
			return errors.New("refusing to write to console, use --output to specify a file")
		}
		return bundle.Merge(ctx, opts.files, dockerCli.Out())
	}

	info, err := os.Lstat(opts.output)
	if err == nil && !info.Mode().IsRegular() {
		return errors.Errorf("output %q is not a regular file", opts.output)
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}

	f, err := os.CreateTemp(filepath.Dir(opts.output), ".buildx-history-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())

	if err := bundle.Merge(ctx, opts.files, f); err != nil {
		f.Close()
		return err
	}
	if info != nil {
		if err := f.Chmod(info.Mode().Perm()); err != nil {
			f.Close()
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}

	return os.Rename(f.Name(), opts.output)
}

func mergeCmd(dockerCli command.Cli) *cobra.Command {
	var options mergeOptions
	cmd := &cobra.Command{
		Use:   "merge [OPTIONS] FILE [FILE...]",
		Short: "Merge exported build records into one bundle",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			options.files = args
			return runMerge(cmd.Context(), dockerCli, options)
		},
		DisableFlagsInUseLine: true,
	}
	cmd.Flags().StringVarP(&options.output, "output", "o", "", "Output file path")
	return cmd
}

package commands

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/containerd/console"
	"github.com/containerd/containerd/v2/pkg/epoch"
	"github.com/containerd/platforms"
	"github.com/docker/buildx/bake"
	"github.com/docker/buildx/bake/hclparser"
	"github.com/docker/buildx/build"
	"github.com/docker/buildx/builder"
	"github.com/docker/buildx/localstate"
	"github.com/docker/buildx/policy"
	"github.com/docker/buildx/util/buildflags"
	"github.com/docker/buildx/util/cobrautil"
	"github.com/docker/buildx/util/cobrautil/completion"
	"github.com/docker/buildx/util/confutil"
	"github.com/docker/buildx/util/desktop"
	"github.com/docker/buildx/util/dockerutil"
	"github.com/docker/buildx/util/dockerutil/dockerconfig"
	"github.com/docker/buildx/util/osutil"
	"github.com/docker/buildx/util/progress"
	"github.com/docker/buildx/util/tracing"
	"github.com/docker/buildx/util/urlutil"
	"github.com/docker/cli/cli/command"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/frontend/dockerfile/dfgitutil"
	"github.com/moby/buildkit/identity"
	"github.com/moby/buildkit/session/auth/authprovider"
	"github.com/moby/buildkit/util/progress/progressui"
	"github.com/pkg/errors"
	"github.com/spf13/cobra"
	"github.com/tonistiigi/go-csvvalue"
	"go.opentelemetry.io/otel/attribute"
)

const (
	bakeEnvFileSeparator = "BUILDX_BAKE_PATH_SEPARATOR"
	bakeEnvFilePath      = "BUILDX_BAKE_FILE"
	bakeEnvFileRelative  = "BUILDX_BAKE_FILE_RELATIVE_PATHS"
)

type bakeOptions struct {
	files     []string
	overrides []string
	vars      []string

	sbom       string
	provenance string
	policy     []string
	allow      []string

	builder      string
	metadataFile string
	exportPush   bool
	exportLoad   bool
	callFunc     string
	jobs         string

	print bool
	list  string

	// TODO: remove deprecated flags
	listTargets bool
	listVars    bool
}

func runBake(ctx context.Context, dockerCli command.Cli, targets []string, in bakeOptions, cFlags commonFlags, filesFromEnv bool) (err error) {
	mp := dockerCli.MeterProvider()

	ctx, end, err := tracing.TraceCurrentCommand(ctx, append([]string{"bake"}, targets...),
		attribute.String("builder", in.builder),
		attribute.StringSlice("targets", targets),
		attribute.StringSlice("files", in.files),
	)
	if err != nil {
		return err
	}
	defer func() {
		end(err)
	}()

	url, cmdContext, targets := bakeArgs(targets)
	if len(targets) == 0 {
		targets = []string{"default"}
	}

	execution, err := parseBakeJobs(in.jobs)
	if err != nil {
		return err
	}

	callFunc, err := buildflags.ParseCallFunc(in.callFunc)
	if err != nil {
		return err
	}

	overrides := in.overrides
	if in.exportPush {
		overrides = append(overrides, "*.push=true")
	}
	if in.exportLoad {
		overrides = append(overrides, "*.load=true")
	}
	if callFunc != nil {
		overrides = append(overrides, fmt.Sprintf("*.call=%s", callFunc.Name))
	}
	if cFlags.noCache != nil {
		overrides = append(overrides, fmt.Sprintf("*.no-cache=%t", *cFlags.noCache))
	}
	if cFlags.pull != nil {
		overrides = append(overrides, fmt.Sprintf("*.pull=%t", *cFlags.pull))
	}
	if in.sbom != "" {
		overrides = append(overrides, fmt.Sprintf("*.attest=%s", buildflags.CanonicalizeAttest("sbom", in.sbom)))
	}
	if in.provenance != "" {
		overrides = append(overrides, fmt.Sprintf("*.attest=%s", buildflags.CanonicalizeAttest("provenance", in.provenance)))
	}

	policyOverrides, disablePolicy, err := bakePolicyOverrides(in.policy)
	if err != nil {
		return err
	} else if len(policyOverrides) > 0 {
		overrides = append(overrides, policyOverrides...)
	}

	contextPathHash, _ := os.Getwd()

	ent, err := bake.ParseEntitlements(in.allow)
	if err != nil {
		return err
	}
	wd, err := os.Getwd()
	if err != nil {
		return errors.Wrapf(err, "failed to get current working directory")
	}
	// filesystem access under the current working directory is allowed by default
	ent.FSRead = append(ent.FSRead, wd)
	ent.FSWrite = append(ent.FSWrite, wd)

	ctx2, cancel := context.WithCancelCause(context.TODO())
	defer cancel(errors.WithStack(context.Canceled))

	var nodes []builder.Node
	var progressConsoleDesc, progressTextDesc string

	if in.print && in.list != "" {
		return errors.New("--print and --list are mutually exclusive")
	}

	// instance only needed for reading remote bake files or building
	var driverType string
	remoteRefFiles := slices.ContainsFunc(in.files, urlutil.IsRemoteURL)
	if url != "" || remoteRefFiles || (!in.print && in.list == "") {
		b, err := builder.New(dockerCli,
			builder.WithName(in.builder),
			builder.WithContextPathHash(contextPathHash),
		)
		if err != nil {
			return err
		}
		if err = updateLastActivity(dockerCli, b.NodeGroup); err != nil {
			return errors.Wrapf(err, "failed to update builder last activity time")
		}
		imageVerifier := policy.DefaultImageVerifier(confutil.NewConfig(dockerCli))
		nodes, err = b.LoadNodes(ctx, builder.WithImageVerifier(imageVerifier))
		if err != nil {
			return err
		}
		progressConsoleDesc = fmt.Sprintf("%s:%s", b.Driver, b.Name)
		progressTextDesc = fmt.Sprintf("building with %q instance using %s driver", b.Name, b.Driver)
		driverType = b.Driver
	}

	var term bool
	if _, err := console.ConsoleFromFile(os.Stderr); err == nil {
		term = true
	}
	attributes := bakeMetricAttributes(dockerCli, driverType, url, cmdContext, targets, &in)

	progressMode := progressui.DisplayMode(cFlags.progress)

	var printer *progress.Printer
	defer func() {
		if printer != nil {
			printer.Wait()
		}
	}()

	makePrinter := func() error {
		var err error
		printer, err = progress.NewPrinter(ctx2, os.Stderr, progressMode,
			progress.WithDesc(progressTextDesc, progressConsoleDesc),
			progress.WithMetrics(mp, attributes),
			progress.WithOnClose(func() {
				printWarnings(os.Stderr, printer.Warnings(), progressMode)
			}),
		)
		return err
	}

	if err := makePrinter(); err != nil {
		return err
	}

	// A -f value that is itself a remote git/http reference is read from
	// its own URL instead of being treated as a filename inside the
	// positional URL (or as a local path). This composes with the
	// positional-URL form: the positional URL's own -f names and per-file
	// remote refs can be mixed freely; definition merge order follows the
	// -f order on the command line (later files override earlier ones).
	refs, hasRefs := partitionRemoteRefFiles(in.files)
	var files []bake.File
	var inp *bake.Input
	if hasRefs {
		refFiles, _, err := readRemoteRefFiles(ctx, nodes, refs, printer)
		if err != nil {
			return err
		}
		var plain []string
		for _, f := range in.files {
			if _, ok := refs[f]; !ok {
				plain = append(plain, f)
			}
		}
		// Only read the remaining (plain) files when there are some, or
		// when a positional URL is present (its default filenames are
		// then read). readBakeFiles with empty names default-discovers
		// local docker-bake.hcl, which would silently override the
		// remote definitions with the working directory's copy.
		if len(plain) > 0 || url != "" {
			plainFiles, plainInp, err := readBakeFiles(ctx, nodes, url, plain, dockerCli.In(), printer, filesFromEnv)
			if err != nil {
				return err
			}
			inp = plainInp
			files = mergeFilesInOrder(in.files, plainFiles, refFiles)
		} else {
			files = mergeFilesInOrder(in.files, nil, refFiles)
		}
	} else {
		files, inp, err = readBakeFiles(ctx, nodes, url, in.files, dockerCli.In(), printer, filesFromEnv)
		if err != nil {
			return err
		}
	}

	if len(files) == 0 {
		return errors.New("couldn't find a bake definition")
	}

	defaults := map[string]string{
		// don't forget to update documentation if you add a new
		// built-in variable: docs/bake-reference.md#built-in-variables
		"BAKE_CMD_CONTEXT":    cmdContext,
		"BAKE_LOCAL_PLATFORM": platforms.Format(platforms.DefaultSpec()),
	}
	vars, err := parseBakeVars(in.vars)
	if err != nil {
		return err
	}
	fileRelativePaths, err := bakeFileRelativePaths()
	if err != nil {
		return err
	}
	parseOpt := bake.ParseOpt{
		FileRelativePaths: fileRelativePaths,
	}

	if in.list != "" {
		cfg, pm, err := bake.ParseFiles(files, defaults, vars, parseOpt)
		if err != nil {
			return err
		}
		if err = printer.Wait(); err != nil {
			return err
		}
		list, err := parseList(in.list)
		if err != nil {
			return err
		}
		switch list.Type {
		case "targets":
			return printTargetList(dockerCli.Out(), list.Format, cfg)
		case "variables":
			return printVars(dockerCli.Out(), list.Format, pm.AllVariables)
		}
	}

	tgts, grps, err := bake.ReadTargets(ctx, files, targets, overrides, defaults, vars, &ent, parseOpt)
	if err != nil {
		return err
	}
	if disablePolicy {
		policy := buildflags.PolicyConfigs{{Disabled: true}}
		for _, t := range tgts {
			t.Policy = slices.Clone(policy)
		}
	}

	var sourceDateEpoch *string
	for _, t := range tgts {
		if _, ok := t.Args[epoch.SourceDateEpochEnv]; ok {
			continue
		}

		v := os.Getenv(epoch.SourceDateEpochEnv)
		sourceDateEpoch = &v

		if *sourceDateEpoch != "" {
			if t.Args == nil {
				t.Args = map[string]*string{}
			}
			t.Args[epoch.SourceDateEpochEnv] = sourceDateEpoch
		}
	}

	// this function can update target context string from the input so call before printOnly check
	bo, err := bake.TargetsToBuildOpt(tgts, inp)
	if err != nil {
		return err
	}

	// make sure local credentials aren't loaded multiple times for different targets
	authProvider := authprovider.NewDockerAuthProvider(authprovider.DockerAuthProviderConfig{
		AuthConfigProvider: dockerconfig.LoadAuthConfig(dockerCli),
	})

	for k, opt := range bo {
		opt.Session = append(opt.Session, authProvider)
		bo[k] = opt
	}

	def := struct {
		Group  map[string]*bake.Group  `json:"group,omitempty"`
		Target map[string]*bake.Target `json:"target"`
	}{
		Group:  grps,
		Target: tgts,
	}

	if in.print {
		if err = printer.Wait(); err != nil {
			return err
		}
		dtdef, err := json.MarshalIndent(def, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(dockerCli.Out(), string(dtdef))
		return err
	}

	for k, opt := range bo {
		if opt.CallFunc != nil {
			cf, err := buildflags.ParseCallFunc(opt.CallFunc.Name)
			if err != nil {
				return err
			}
			if cf == nil {
				opt.CallFunc = nil
				bo[k] = opt
			} else {
				opt.CallFunc.Name = cf.Name
			}
		}
	}

	exp, err := ent.Validate(bo)
	if err != nil {
		return err
	}
	if progressMode == progressui.RawJSONMode {
		if err := exp.Check(url != ""); err != nil {
			return err
		}
	} else {
		if err := exp.Prompt(ctx, url != "", &syncWriter{w: dockerCli.Err(), wait: printer.Wait}); err != nil {
			return err
		}
	}
	if printer.IsDone() {
		// init new printer as old one was stopped to show the prompt
		if err := makePrinter(); err != nil {
			return err
		}
	}

	if err := saveLocalStateGroup(dockerCli, in, targets, bo); err != nil {
		return err
	}

	done := timeBuildCommand(mp, attributes)
	var bh *build.Handler
	if execution.Mode != build.ExecutionModeFailFast || execution.Parallel > 0 {
		bh = &build.Handler{
			Execution: execution,
		}
	}
	var targetResults map[string]build.TargetResult
	if execution.Mode == build.ExecutionModeDeferError && len(bo) > 1 {
		targetResults = make(map[string]build.TargetResult, len(bo))
		var resultsMu sync.Mutex
		bh.Completed = func(name string, result build.TargetResult) {
			resultsMu.Lock()
			defer resultsMu.Unlock()
			targetResults[name] = result
		}
	}
	resp, retErr := build.Build(ctx, nodes, bo, dockerutil.NewClient(dockerCli), confutil.NewConfig(dockerCli), printer, bh)
	if retErr != nil && len(targetResults) > 0 {
		writeBakeTargetSummary(printer.Write, slices.Sorted(maps.Keys(bo)), targetResults)
	}
	if err := printer.Wait(); retErr == nil {
		retErr = err
	}
	if retErr != nil {
		err = wrapBuildError(retErr, true)
	}
	done(err)

	if err == nil && progressMode != progressui.QuietMode && progressMode != progressui.RawJSONMode {
		desktop.PrintBuildDetails(os.Stderr, printer.BuildRefs(), term)
	}
	if len(in.metadataFile) > 0 && (err == nil || execution.Mode == build.ExecutionModeDeferError) {
		dt := make(map[string]any)
		for t, r := range resp {
			dt[t] = decodeExporterResponse(r.ExporterResponse)
		}
		if callFunc == nil {
			if warnings := printer.Warnings(); len(warnings) > 0 && confutil.MetadataWarningsEnabled() {
				dt["buildx.build.warnings"] = warnings
			}
		}
		if metaErr := writeMetadataFile(in.metadataFile, dt); metaErr != nil {
			if err != nil {
				return stderrors.Join(err, metaErr)
			}
			return metaErr
		}
	}
	if err != nil {
		return err
	}

	var callFormatJSON bool
	jsonResults := map[string]map[string]any{}
	if callFunc != nil {
		callFormatJSON = callFunc.Format == "json"
	}
	var sep bool
	var exitCode int

	names := make([]string, 0, len(bo))
	for name := range bo {
		names = append(names, name)
	}
	slices.Sort(names)

	for _, name := range names {
		req := bo[name]
		if req.CallFunc == nil {
			continue
		}

		pf := &buildflags.CallFunc{
			Name:         req.CallFunc.Name,
			Format:       req.CallFunc.Format,
			IgnoreStatus: req.CallFunc.IgnoreStatus,
		}

		if callFunc != nil {
			pf.Format = callFunc.Format
			pf.IgnoreStatus = callFunc.IgnoreStatus
		}

		var res map[string]string
		if sp, ok := resp[name]; ok {
			res = sp.ExporterResponse
		}

		if callFormatJSON {
			jsonResults[name] = map[string]any{}
			buf := &bytes.Buffer{}
			if code, err := printResult(buf, pf, res, name, &req.Inputs); err != nil {
				jsonResults[name]["error"] = err.Error()
				exitCode = 1
			} else if code != 0 && exitCode == 0 {
				exitCode = code
			}
			m := map[string]*json.RawMessage{}
			if err := json.Unmarshal(buf.Bytes(), &m); err == nil {
				for k, v := range m {
					jsonResults[name][k] = v
				}
			} else {
				jsonResults[name][pf.Name] = json.RawMessage(buf.Bytes())
			}
		} else {
			if sep {
				fmt.Fprintln(dockerCli.Out())
			} else {
				sep = true
			}
			fmt.Fprintf(dockerCli.Out(), "%s\n", name)
			if descr := tgts[name].Description; descr != "" {
				fmt.Fprintf(dockerCli.Out(), "%s\n", descr)
			}

			fmt.Fprintln(dockerCli.Out())
			if code, err := printResult(dockerCli.Out(), pf, res, name, &req.Inputs); err != nil {
				fmt.Fprintf(dockerCli.Out(), "error: %v\n", err)
				exitCode = 1
			} else if code != 0 && exitCode == 0 {
				exitCode = code
			}
		}
	}
	if callFormatJSON {
		out := struct {
			Group  map[string]*bake.Group    `json:"group,omitempty"`
			Target map[string]map[string]any `json:"target"`
		}{
			Group:  grps,
			Target: map[string]map[string]any{},
		}

		for name, def := range tgts {
			out.Target[name] = map[string]any{
				"build": def,
			}
			if res, ok := jsonResults[name]; ok {
				printName := bo[name].CallFunc.Name
				if printName == "lint" {
					printName = "check"
				}
				out.Target[name][printName] = res
			}
		}
		dt, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(dockerCli.Out(), string(dt))
	}

	for _, name := range names {
		if sp, ok := resp[name]; ok {
			if v, ok := sp.ExporterResponse["frontend.result.inlinemessage"]; ok {
				fmt.Fprintf(dockerCli.Out(), "\n# %s\n%s\n", name, v)
			}
		}
	}

	if exitCode != 0 {
		return cobrautil.ExitCodeError(exitCode)
	}

	return nil
}

func writeBakeTargetSummary(log progress.Logger, names []string, results map[string]build.TargetResult) {
	progress.Wrap("[internal] target results", log, func(sub progress.SubLogger) error {
		for _, name := range names {
			status := "not started"
			if result, ok := results[name]; ok {
				switch {
				case result.Aborted:
					status = "aborted"
				case result.Err != nil:
					status = "failed"
				default:
					status = "succeeded"
				}
			}
			now := time.Now()
			sub.SetStatus(&client.VertexStatus{
				ID:        name + ": " + status,
				Name:      status,
				Timestamp: now,
				Started:   &now,
				Completed: &now,
			})
		}
		return nil
	})
}

func parseBakeJobs(value string) (build.Execution, error) {
	execution := build.Execution{Mode: build.ExecutionModeFailFast}
	value = strings.TrimSpace(value)
	if value == "" {
		return execution, nil
	}
	if _, err := strconv.Atoi(value); err == nil {
		value = "parallel=" + value
	}

	fields, err := csvvalue.Fields(value, nil)
	if err != nil {
		return execution, errors.Wrap(err, "invalid jobs option")
	}

	seen := map[string]bool{}
	for _, field := range fields {
		key, val, ok := strings.Cut(strings.TrimSpace(field), "=")
		if !ok {
			key, val = "mode", key
		}
		key = strings.ToLower(strings.TrimSpace(key))
		val = strings.TrimSpace(val)
		if seen[key] {
			return execution, errors.Errorf("duplicate jobs option %q", key)
		}
		seen[key] = true
		switch key {
		case "mode":
			switch mode := build.ExecutionMode(val); mode {
			case build.ExecutionModeFailFast, build.ExecutionModeDeferOutput, build.ExecutionModeDeferError:
				execution.Mode = mode
			default:
				return execution, errors.Errorf("invalid jobs mode %q", val)
			}
		case "parallel":
			n, err := strconv.Atoi(val)
			if err != nil || n < 0 {
				return execution, errors.Errorf("invalid jobs parallel value %q: must be a non-negative integer", val)
			}
			execution.Parallel = n
		default:
			return execution, errors.Errorf("unknown jobs option %q", key)
		}
	}
	return execution, nil
}

func bakeCmd(dockerCli command.Cli, rootOpts *rootOptions) *cobra.Command {
	var options bakeOptions
	var cFlags commonFlags

	cmd := &cobra.Command{
		Use:     "bake [OPTIONS] [TARGET...]",
		Aliases: []string{"f"},
		Short:   "Build from a file",
		RunE: func(cmd *cobra.Command, args []string) error {
			filesFromEnv := false
			if len(options.files) == 0 {
				if envFiles, err := bakeEnvFiles(os.LookupEnv); err != nil {
					return err
				} else if len(envFiles) > 0 {
					options.files = envFiles
					filesFromEnv = true
				}
			}
			// reset to nil to avoid override is unset
			if !cmd.Flags().Lookup("no-cache").Changed {
				cFlags.noCache = nil
			}
			if !cmd.Flags().Lookup("pull").Changed {
				cFlags.pull = nil
			}
			if options.list == "" {
				if options.listTargets {
					options.list = "targets"
				} else if options.listVars {
					options.list = "variables"
				}
			}
			options.builder = rootOpts.builder
			options.metadataFile = cFlags.metadataFile
			// Other common flags (noCache, pull and progress) are processed in runBake function.
			return runBake(cmd.Context(), dockerCli, args, options, cFlags, filesFromEnv)
		},
		ValidArgsFunction:     completion.BakeTargets(options.files),
		DisableFlagsInUseLine: true,
	}

	flags := cmd.Flags()

	flags.StringArrayVarP(&options.files, "file", "f", []string{}, "Build definition file")
	flags.BoolVar(&options.exportLoad, "load", false, `Shorthand for "--set=*.output=type=docker". Conditional.`)
	flags.BoolVar(&options.exportPush, "push", false, `Shorthand for "--set=*.output=type=registry". Conditional.`)
	flags.StringVar(&options.sbom, "sbom", "", `Shorthand for "--set=*.attest=type=sbom"`)
	flags.StringVar(&options.provenance, "provenance", "", `Shorthand for "--set=*.attest=type=provenance"`)
	flags.StringArrayVar(&options.policy, "policy", []string{}, `Global policy evaluation options (format: "[disabled=true|false][,strict=true|false][,log-level=level]")`)
	flags.StringArrayVar(&options.overrides, "set", nil, `Override target value (e.g., "targetpattern.key=value")`)
	flags.StringArrayVar(&options.vars, "var", nil, `Set a variable value (e.g., "name=value")`)
	flags.StringVar(&options.callFunc, "call", "build", `Set method for evaluating build ("check", "outline", "targets")`)
	flags.StringArrayVar(&options.allow, "allow", nil, "Allow build to access specified resources")
	flags.StringVarP(&options.jobs, "jobs", "j", "fail-fast", `Set target execution behavior (format: "N" or "mode[,parallel=N]")`)

	flags.VarPF(callAlias(&options.callFunc, "check"), "check", "", `Shorthand for "--call=check"`)
	flags.Lookup("check").NoOptDefVal = "true"

	flags.BoolVar(&options.print, "print", false, "Print the options without building")
	flags.StringVar(&options.list, "list", "", "List targets or variables")

	// TODO: remove deprecated flags
	flags.BoolVar(&options.listTargets, "list-targets", false, "List available targets")
	flags.MarkHidden("list-targets")
	flags.MarkDeprecated("list-targets", "list-targets is deprecated, use list=targets instead")
	flags.BoolVar(&options.listVars, "list-variables", false, "List defined variables")
	flags.MarkHidden("list-variables")
	flags.MarkDeprecated("list-variables", "list-variables is deprecated, use list=variables instead")

	commonBuildFlags(&cFlags, flags)

	return cmd
}

func bakePolicyOverrides(in []string) ([]string, bool, error) {
	configs, err := buildflags.ParsePolicyConfigs(in)
	if err != nil {
		return nil, false, err
	}
	overrides := make([]string, 0, len(in))
	for i, cfg := range configs {
		if len(cfg.Files) > 0 {
			return nil, false, errors.New(`--policy does not accept filename; define policy files in the bake definition`)
		}
		if cfg.Reset {
			return nil, false, errors.New(`--policy does not accept reset; define policy composition in the bake definition`)
		}
		if cfg.Disabled {
			if cfg.Strict != nil || cfg.LogLevel != nil || len(configs) > 1 {
				return nil, false, errors.New("disabled policy cannot be combined with other policy flags")
			}
			return nil, true, nil
		}
		overrides = append(overrides, "*.policy+="+in[i])
	}
	return overrides, false, nil
}

func bakeEnvFiles(lookup func(string) (string, bool)) ([]string, error) {
	sep, _ := lookup(bakeEnvFileSeparator)
	if sep == "" {
		sep = string(os.PathListSeparator)
	}
	f, ok := lookup(bakeEnvFilePath)
	if ok {
		return cleanPaths(strings.Split(f, sep))
	}
	return []string{}, nil
}

func cleanPaths(p []string) ([]string, error) {
	var paths []string
	for _, f := range p {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if f == "-" {
			paths = append(paths, f)
			continue
		}
		if _, err := os.Stat(f); err != nil {
			return nil, err
		}
		paths = append(paths, f)
	}
	return paths, nil
}

func saveLocalStateGroup(dockerCli command.Cli, in bakeOptions, targets []string, bo map[string]build.Options) error {
	l, err := localstate.New(confutil.NewConfig(dockerCli))
	if err != nil {
		return err
	}

	defer l.MigrateIfNeeded()

	prm := confutil.MetadataProvenance()
	if len(in.metadataFile) == 0 {
		prm = confutil.MetadataProvenanceModeDisabled
	}
	groupRef := identity.NewID()
	refs := make([]string, 0, len(bo))
	for k, b := range bo {
		if b.CallFunc != nil {
			continue
		}
		b.Ref = identity.NewID()
		b.GroupRef = groupRef
		b.ProvenanceResponseMode = prm
		refs = append(refs, b.Ref)
		bo[k] = b
	}
	if len(refs) == 0 {
		return nil
	}

	return l.SaveGroup(groupRef, localstate.StateGroup{
		Refs:    refs,
		Targets: targets,
	})
}

// bakeArgs will retrieve the remote url, command context, and targets
// from the command line arguments.
func bakeArgs(args []string) (url, cmdContext string, targets []string) {
	cmdContext, targets = "cwd://", args
	if len(targets) == 0 || !urlutil.IsRemoteURL(targets[0]) {
		return url, cmdContext, targets
	}
	url, targets = targets[0], targets[1:]
	if len(targets) == 0 || !urlutil.IsRemoteURL(targets[0]) {
		return url, cmdContext, targets
	}
	cmdContext, targets = targets[0], targets[1:]
	return url, cmdContext, targets
}

func bakeFileRelativePaths() (bool, error) {
	v := strings.TrimSpace(os.Getenv(bakeEnvFileRelative))
	if v == "" {
		return false, nil
	}
	enabled, err := strconv.ParseBool(v)
	if err != nil {
		return false, errors.Wrapf(err, "failed to parse %s value %q", bakeEnvFileRelative, v)
	}
	return enabled, nil
}

func readBakeFiles(ctx context.Context, nodes []builder.Node, url string, names []string, stdin io.Reader, pw progress.Writer, filesFromEnv bool) (files []bake.File, inp *bake.Input, err error) {
	var lnames []string // local
	var rnames []string // remote
	var anames []string // both
	for _, v := range names {
		if tname, ok := strings.CutPrefix(v, "cwd://"); ok {
			lnames = append(lnames, tname)
			anames = append(anames, tname)
		} else {
			rnames = append(rnames, v)
			anames = append(anames, v)
		}
	}

	if url != "" {
		var rfiles []bake.File
		rfiles, inp, err = bake.ReadRemoteFiles(ctx, nodes, url, rnames, pw)
		if err != nil {
			return nil, nil, err
		}
		files = append(files, rfiles...)
	}

	if len(lnames) > 0 || url == "" {
		var lfiles []bake.File
		where := ""
		if filesFromEnv {
			where = " from " + bakeEnvFilePath + " env"
		}
		progress.Wrap("[internal] load local bake definitions"+where, pw.Write, func(sub progress.SubLogger) error {
			if url != "" {
				lfiles, err = bake.ReadLocalFiles(lnames, stdin, sub)
			} else {
				lfiles, err = bake.ReadLocalFiles(anames, stdin, sub)
			}
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
		files = append(files, lfiles...)
	}

	return
}

// partitionRemoteRefFiles splits the -f values into those that are themselves
// remote references (git refs like https://host/repo.git#ref:path or plain
// http(s) file URLs) and everything else. The returned map keys are the
// original -f values; the values are deduplicated indices so repeated refs
// are fetched once while still being mergeable at their original positions.
func partitionRemoteRefFiles(files []string) (map[string]int, bool) {
	refs := make(map[string]int)
	for i, f := range files {
		if urlutil.IsRemoteURL(f) {
			refs[f] = i
		}
	}
	return refs, len(refs) > 0
}

// readRemoteRefFiles fetches each referenced file from its own URL via the
// builder (git/HTTP context read), reusing ReadRemoteFiles per distinct URL.
// It returns the fetched files keyed by their ref value along with the refs
// in a deterministic (sorted) order for callers that need one.
func readRemoteRefFiles(ctx context.Context, nodes []builder.Node, refs map[string]int, pw progress.Writer) (map[string]bake.File, []string, error) {
	ordered := make([]string, 0, len(refs))
	for ref := range refs {
		ordered = append(ordered, ref)
	}
	sort.Strings(ordered)

	out := make(map[string]bake.File, len(ordered))
	seen := make(map[string]struct{}, len(ordered))
	for _, ref := range ordered {
		if _, ok := seen[ref]; ok {
			continue
		}
		seen[ref] = struct{}{}
		remoteURL, fileName := remoteRefFileTarget(ref)
		// nil names → filesFromRef's default-filename discovery
		// (docker-bake.hcl, compose files, …) inside the ref.
		names := []string(nil)
		if fileName != "" {
			names = []string{fileName}
		}
		rf, _, err := bake.ReadRemoteFiles(ctx, nodes, remoteURL, names, pw)
		if err != nil {
			return nil, nil, err
		}
		if len(rf) == 0 {
			return nil, nil, errors.Errorf("no bake definition file found at %s", ref)
		}
		// keep the original ref as the File name so downstream merge
		// order and provenance attribute it to what the user passed
		rf[0].Name = ref
		out[ref] = rf[0]
	}
	return out, ordered, nil
}

// remoteRefFileTarget splits a per-file remote reference into the remote
// context URL to fetch and the file name to read from it. Git refs use the
// "#ref:subdir" grammar where the trailing segment is a DIRECTORY; when it
// names a file, the URL is rewritten so the file's parent becomes the
// context subdir and the file itself is the requested name. HTTP(S) refs
// keep their full URL as-is (the URL *is* the file).
func remoteRefFileTarget(ref string) (remoteURL, fileName string) {
	if urlutil.IsHTTPURL(ref) && !strings.Contains(ref, ".git") {
		return ref, ""
	}
	g, ok, err := dfgitutil.ParseGitRef(ref)
	if err != nil || !ok {
		// plain http(s) file URL
		return ref, ""
	}
	if g.SubDir == "" {
		return ref, ""
	}
	// git ref with a path: treat the path as a FILE (this is the per-file
	// -f form), rooting the context at its parent directory.
	remoteURL = strings.TrimSuffix(ref, ":"+g.SubDir)
	if dir := path.Dir(g.SubDir); dir != "." && dir != "/" {
		remoteURL += ":" + dir
	}
	return remoteURL, path.Base(g.SubDir)
}

// mergeFilesInOrder reassembles the parsed files so the bake definition
// merge order matches the -f order: every remote-ref file lands at its
// original command-line position relative to the files read by
// readBakeFiles (which arrive in the order their names were given).
func mergeFilesInOrder(refsInOrder []string, plainFiles []bake.File, refFiles map[string]bake.File) []bake.File {
	var out []bake.File
	pi := 0
	for _, f := range refsInOrder {
		if fl, ok := refFiles[f]; ok {
			out = append(out, fl)
			continue
		}
		if pi < len(plainFiles) {
			out = append(out, plainFiles[pi])
			pi++
		}
	}
	out = append(out, plainFiles[pi:]...)
	return out
}

type listEntry struct {
	Type   string
	Format string
}

func parseList(input string) (listEntry, error) {
	res := listEntry{}

	fields, err := csvvalue.Fields(input, nil)
	if err != nil {
		return res, err
	}

	if len(fields) == 1 && fields[0] == input && !strings.HasPrefix(input, "type=") {
		res.Type = input
	}

	if res.Type == "" {
		for _, field := range fields {
			key, value, ok := strings.Cut(field, "=")
			if !ok {
				return res, errors.Errorf("invalid value %s", field)
			}
			key = strings.TrimSpace(strings.ToLower(key))
			switch key {
			case "type":
				res.Type = value
			case "format":
				res.Format = value
			default:
				return res, errors.Errorf("unexpected key '%s' in '%s'", key, field)
			}
		}
	}
	if res.Format == "" {
		res.Format = "table"
	}

	switch res.Type {
	case "targets", "variables":
	default:
		return res, errors.Errorf("invalid list type %q", res.Type)
	}

	switch res.Format {
	case "table", "json":
	default:
		return res, errors.Errorf("invalid list format %q", res.Format)
	}

	return res, nil
}

func parseBakeVars(values []string) (map[string]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	vars := make(map[string]string, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		key, val, ok := strings.Cut(value, "=")
		if !ok {
			return nil, errors.Errorf("invalid variable %q, expected key=value", value)
		}
		if key == "" {
			return nil, errors.Errorf("invalid variable %q, key is empty", value)
		}
		vars[key] = val
	}
	return vars, nil
}

func printVars(w io.Writer, format string, vars []*hclparser.Variable) error {
	slices.SortFunc(vars, func(a, b *hclparser.Variable) int {
		return cmp.Compare(a.Name, b.Name)
	})

	if format == "json" {
		if vars == nil {
			vars = []*hclparser.Variable{}
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(vars)
	}

	tw := tabwriter.NewWriter(w, 1, 8, 1, '\t', 0)
	defer tw.Flush()

	tw.Write([]byte("VARIABLE\tTYPE\tVALUE\tDESCRIPTION\n"))

	for _, v := range vars {
		var value string
		if v.Value != nil {
			value = *v.Value
		} else {
			value = "<null>"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", v.Name, v.Type, value, v.Description)
	}
	return nil
}

func printTargetList(w io.Writer, format string, cfg *bake.Config) error {
	type targetOrGroup struct {
		name   string
		target *bake.Target
		group  *bake.Group
	}

	list := make([]targetOrGroup, 0, len(cfg.Targets)+len(cfg.Groups))
	for _, tgt := range cfg.Targets {
		list = append(list, targetOrGroup{name: tgt.Name, target: tgt})
	}
	for _, grp := range cfg.Groups {
		list = append(list, targetOrGroup{name: grp.Name, group: grp})
	}

	slices.SortFunc(list, func(a, b targetOrGroup) int {
		return cmp.Compare(a.name, b.name)
	})

	var tw *tabwriter.Writer
	if format == "table" {
		tw = tabwriter.NewWriter(w, 1, 8, 1, '\t', 0)
		defer tw.Flush()
		tw.Write([]byte("TARGET\tDESCRIPTION\n"))
	}

	type targetList struct {
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
		Group       bool   `json:"group,omitempty"`
	}
	targetsList := []targetList{}

	for _, tgt := range list {
		if strings.HasPrefix(tgt.name, "_") {
			// convention for a private target
			continue
		}
		var descr string
		if tgt.target != nil {
			descr = tgt.target.Description
			targetsList = append(targetsList, targetList{Name: tgt.name, Description: descr})
		} else if tgt.group != nil {
			descr = tgt.group.Description
			if len(tgt.group.Targets) > 0 {
				slices.Sort(tgt.group.Targets)
				names := strings.Join(tgt.group.Targets, ", ")
				if descr != "" {
					descr += " (" + names + ")"
				} else {
					descr = names
				}
			}
			targetsList = append(targetsList, targetList{Name: tgt.name, Description: descr, Group: true})
		}
		if format == "table" {
			fmt.Fprintf(tw, "%s\t%s\n", tgt.name, descr)
		}
	}

	if format == "json" {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(targetsList)
	}

	return nil
}

func bakeMetricAttributes(dockerCli command.Cli, driverType, url, cmdContext string, targets []string, options *bakeOptions) attribute.Set {
	return attribute.NewSet(
		commandNameAttribute.String("bake"),
		attribute.Stringer(string(commandOptionsHash), &bakeOptionsHash{
			bakeOptions: options,
			cfg:         confutil.NewConfig(dockerCli),
			url:         url,
			cmdContext:  cmdContext,
			targets:     targets,
		}),
		driverNameAttribute.String(options.builder),
		driverTypeAttribute.String(driverType),
	)
}

type bakeOptionsHash struct {
	*bakeOptions
	cfg        *confutil.Config
	url        string
	cmdContext string
	targets    []string
	result     string
	resultOnce sync.Once
}

func (o *bakeOptionsHash) String() string {
	o.resultOnce.Do(func() {
		url := o.url
		cmdContext := o.cmdContext
		if cmdContext == "cwd://" {
			// Resolve the directory if the cmdContext is the current working directory.
			cmdContext = osutil.GetWd()
		}

		// Sort the inputs for files and targets since the ordering
		// doesn't matter, but avoid modifying the original slice.
		files := immutableSort(o.files)
		targets := immutableSort(o.targets)

		joinedFiles := strings.Join(files, ",")
		joinedTargets := strings.Join(targets, ",")
		salt := o.cfg.TryNodeIdentifier()

		h := sha256.New()
		for _, s := range []string{url, cmdContext, joinedFiles, joinedTargets, salt} {
			_, _ = io.WriteString(h, s)
			h.Write([]byte{0})
		}
		o.result = hex.EncodeToString(h.Sum(nil))
	})
	return o.result
}

// immutableSort will sort the entries in s without modifying the original slice.
func immutableSort(s []string) []string {
	if !sort.StringsAreSorted(s) {
		cpy := make([]string, len(s))
		copy(cpy, s)
		sort.Strings(cpy)
		return cpy
	}
	return s
}

type syncWriter struct {
	w    io.Writer
	once sync.Once
	wait func() error
}

func (w *syncWriter) Write(p []byte) (n int, err error) {
	w.once.Do(func() {
		if w.wait != nil {
			err = w.wait()
		}
	})
	if err != nil {
		return 0, err
	}
	return w.w.Write(p)
}

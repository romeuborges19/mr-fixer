package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"text/tabwriter"

	"github.com/romeuborges19/mr-fixer/internal/config"
	"github.com/romeuborges19/mr-fixer/internal/domain"
	"github.com/romeuborges19/mr-fixer/internal/engine"
	"github.com/romeuborges19/mr-fixer/internal/forge/gitlab"
	"github.com/romeuborges19/mr-fixer/internal/gitlocal"
	"github.com/romeuborges19/mr-fixer/internal/harness/herdr"
	"github.com/romeuborges19/mr-fixer/internal/notify"
	"github.com/romeuborges19/mr-fixer/internal/ports"
	"github.com/romeuborges19/mr-fixer/internal/store/sqlite"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}

	var err error
	switch os.Args[1] {
	case "run":
		err = runDaemon(os.Args[2:])
	case "status":
		err = runStatus(os.Args[2:])
	case "doctor":
		err = runDoctor(os.Args[2:])
	case "init-config":
		err = runInitConfig(os.Args[2:])
	case "-h", "--help", "help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", os.Args[1])
		printUsage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println(`mr-fixer — watch open GitLab MRs for open workspaces and dispatch review fixes

Usage:
  mr-fixer run [--config path] [--debug]
  mr-fixer status [--config path]
  mr-fixer doctor [--config path]
  mr-fixer init-config [--config path] [--force]`)
}

func buildHarness(cfg config.Config, logger *slog.Logger) (ports.WorkspaceHarness, error) {
	switch cfg.Harness.Type {
	case "herdr":
		return herdr.New(cfg.Harness.Herdr, logger), nil
	default:
		return nil, fmt.Errorf("unsupported harness.type %q", cfg.Harness.Type)
	}
}

func engineConfig(cfg config.Config) engine.Config {
	return engine.Config{
		WorkspaceReconcile:  cfg.Polling.WorkspaceReconcile,
		MRDiscoveryInterval: cfg.Polling.MRDiscoveryInterval,
		MRWatchInterval:     cfg.Polling.MRWatchInterval,
		Batch: engine.BatchConfig{
			DebounceWindow:    cfg.Polling.DebounceWindow,
			SubmitGraceWindow: cfg.Polling.SubmitGraceWindow,
			MaxBatchWait:      cfg.Polling.MaxBatchWait,
		},
		IgnoredBranches:           cfg.Forge.GitLab.IgnoredBranches,
		IgnoredAuthors:            cfg.Forge.GitLab.IgnoredAuthors,
		AllowedAuthors:            cfg.Forge.GitLab.AllowedAuthors,
		MinAuthorAccessLevel:      cfg.Forge.GitLab.MinAuthorLevel(),
		IgnoreResolvedDiscussions: cfg.Forge.GitLab.IgnoreResolvedDiscussions,
		IgnoreExistingBacklog:     cfg.Behavior.OnWorkspaceOpenBacklog == "ignore_existing",
		RequireCleanTreeOnSpawn:   cfg.Behavior.RequireCleanTreeOnSpawn,
		OnlyAuthoredMRs:           cfg.Behavior.OnlyAuthoredMRs,
		StateRetention:            cfg.StateRetention,
	}
}

func runDaemon(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.yaml")
	debug := fs.Bool("debug", false, "enable debug logging")
	if err := fs.Parse(args); err != nil {
		return err
	}

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	harness, err := buildHarness(cfg, logger)
	if err != nil {
		return err
	}
	forge := gitlab.New(cfg.Forge.GitLab, logger)
	gitInsp := gitlocal.NewInspector(cfg.Git.Timeout)
	store, err := sqlite.Open(cfg.StateDB)
	if err != nil {
		return err
	}
	defer store.Close()

	promptRenderer, err := engine.NewPromptRenderer(cfg.Behavior.PromptTemplateFile)
	if err != nil {
		return err
	}
	notifier := notify.NewDesktop(cfg.Behavior.EnableDesktopNotify, logger)

	coord := engine.NewCoordinator(engineConfig(cfg), harness, forge, gitInsp, store, notifier, promptRenderer, logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if len(cfg.Forge.GitLab.AllowedAuthors) == 0 && cfg.Forge.GitLab.MinAuthorLevel() == domain.AccessLevelNone {
		logger.Warn("every comment author is trusted: review comments from anyone who can comment reach the fixer agent; set forge.gitlab.allowed_authors or min_author_access_level")
	}
	logger.Info("mr-fixer daemon started", "harness", harness.Name(), "state_db", cfg.StateDB)
	err = coord.Run(ctx)
	if errors.Is(err, context.Canceled) {
		logger.Info("mr-fixer daemon stopped")
		return nil
	}
	return err
}

func runStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.yaml")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	harness, err := buildHarness(cfg, logger)
	if err != nil {
		return err
	}
	gitInsp := gitlocal.NewInspector(cfg.Git.Timeout)
	ctx := context.Background()

	fmt.Printf("Open Workspaces (%s):\n", harness.Name())
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	workspaces, err := harness.ListOpenWorkspaces(ctx)
	if err != nil {
		fmt.Printf("  (error listing workspaces: %v)\n", err)
	} else {
		_, _ = fmt.Fprintln(tw, "  WORKSPACE\tBRANCH\tREMOTE\tDIRTY\tROOT")
		for _, ws := range workspaces {
			wt, err := gitInsp.Inspect(ctx, ws.CWD)
			if err != nil || wt == nil {
				continue
			}
			_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\t%v\t%s\n", ws.WorkspaceID, wt.Branch, wt.Remote.Key(), wt.Dirty, wt.Root)
		}
		_ = tw.Flush()
	}

	store, err := sqlite.Open(cfg.StateDB)
	if err != nil {
		return err
	}
	defer store.Close()

	mrs, err := store.ListWatchedMRs(ctx)
	if err != nil {
		return err
	}
	fmt.Println("\nKnown Watched MRs:")
	if len(mrs) == 0 {
		fmt.Println("  (none)")
	} else {
		tw = tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  MR\tBRANCH\tSTATE\tFIXER\tUPDATED")
		for _, m := range mrs {
			_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\n", m.MRKey, m.SourceBranch, m.LastState, m.FixerAgentID, m.UpdatedAt.Format("2006-01-02 15:04:05"))
		}
		_ = tw.Flush()
	}

	dispatches, err := store.ListRecentDispatches(ctx, 10)
	if err != nil {
		return err
	}
	fmt.Println("\nRecent Dispatches:")
	if len(dispatches) == 0 {
		fmt.Println("  (none)")
	} else {
		tw = tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  TIME\tMR\tAGENT\tSTATUS\tNOTES\tERROR")
		for _, d := range dispatches {
			_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%d\t%s\n", d.CreatedAt.Format("2006-01-02 15:04:05"), d.MRKey, d.AgentID, d.Status, len(d.NoteIDs), d.ErrorText)
		}
		_ = tw.Flush()
	}
	return nil
}

func runDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.yaml")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	harness, err := buildHarness(cfg, logger)
	if err != nil {
		return err
	}

	diagnosers := []ports.Diagnoser{
		gitlocal.NewInspector(cfg.Git.Timeout),
		gitlab.New(cfg.Forge.GitLab, logger),
		notify.NewDesktop(cfg.Behavior.EnableDesktopNotify, logger),
	}
	if d, ok := harness.(ports.Diagnoser); ok {
		diagnosers = append(diagnosers, d)
	}

	promptCheck := ports.Diagnostic{Name: "prompt template", Detail: "default (embedded)"}
	if path := cfg.Behavior.PromptTemplateFile; path != "" {
		promptCheck.Detail = path
	}
	if _, err := engine.NewPromptRenderer(cfg.Behavior.PromptTemplateFile); err != nil {
		promptCheck.Err = err
	}

	ctx := context.Background()
	results := []ports.Diagnostic{promptCheck}
	for _, d := range diagnosers {
		results = append(results, d.Diagnose(ctx)...)
	}

	failed := false
	for _, res := range results {
		if res.Err != nil {
			fmt.Printf("[FAIL] %s: %v\n", res.Name, res.Err)
			failed = true
			continue
		}
		fmt.Printf("[OK]   %s: %s\n", res.Name, res.Detail)
	}

	if failed {
		return errors.New("one or more doctor checks failed")
	}
	return nil
}

func runInitConfig(args []string) error {
	fs := flag.NewFlagSet("init-config", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to write config.yaml")
	force := fs.Bool("force", false, "overwrite existing config")
	if err := fs.Parse(args); err != nil {
		return err
	}

	target := *cfgPath
	if target == "" {
		var err error
		target, err = config.DefaultConfigPath()
		if err != nil {
			return err
		}
	}
	if !*force {
		if _, err := os.Stat(target); err == nil {
			return fmt.Errorf("config already exists at %s (pass --force to overwrite)", target)
		}
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	raw, err := config.Default().MarshalYAMLString()
	if err != nil {
		return err
	}
	if err := os.WriteFile(target, []byte(raw), 0o600); err != nil {
		return err
	}
	fmt.Printf("Wrote default config to %s\n", target)
	return nil
}

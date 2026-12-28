package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/romeuborges19/mr-fixer/internal/config"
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
	forge := gitlab.New(cfg.Forge.GitLab)
	gitInsp := gitlocal.NewInspector()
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

	coord := engine.NewCoordinator(cfg, harness, forge, gitInsp, store, notifier, promptRenderer, logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	logger.Info("mr-fixer daemon started", "harness", harness.Name(), "template", cfg.Harness.Herdr.Template, "state_db", cfg.StateDB)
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
	gitInsp := gitlocal.NewInspector()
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
	ctx := context.Background()
	failed := false

	check := func(name string, fn func() (string, error)) {
		msg, err := fn()
		if err != nil {
			fmt.Printf("[FAIL] %s: %v\n", name, err)
			failed = true
			return
		}
		fmt.Printf("[OK]   %s: %s\n", name, msg)
	}

	check("git", func() (string, error) {
		out, err := exec.CommandContext(ctx, "git", "--version").Output()
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(out)), nil
	})

	if cfg.Harness.Type == "herdr" {
		check("hc", func() (string, error) {
			out, err := exec.CommandContext(ctx, cfg.Harness.Herdr.HCBin, "--version").Output()
			if err != nil {
				return "", err
			}
			return strings.TrimSpace(string(out)), nil
		})
		check("herdr template", func() (string, error) {
			out, err := exec.CommandContext(ctx, cfg.Harness.Herdr.HCBin, "templates", "--json").Output()
			if err != nil {
				return "", err
			}
			var resp struct {
				Templates []struct {
					Name    string `json:"name"`
					Command string `json:"command"`
				} `json:"templates"`
			}
			if err := json.Unmarshal(out, &resp); err != nil {
				return "", err
			}
			for _, t := range resp.Templates {
				if t.Name == cfg.Harness.Herdr.Template {
					return fmt.Sprintf("%s (%s)", t.Name, t.Command), nil
				}
			}
			return "", fmt.Errorf("template %q not found in `hc templates`", cfg.Harness.Herdr.Template)
		})
	}

	forge := gitlab.New(cfg.Forge.GitLab)
	for _, h := range cfg.Forge.GitLab.Hosts {
		host := h.Host
		check("gitlab "+host, func() (string, error) {
			user, err := forge.CurrentUser(ctx, host)
			if err != nil {
				return "", err
			}
			return "authenticated as @" + user, nil
		})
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

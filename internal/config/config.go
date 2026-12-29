package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/romeuborges19/mr-fixer/internal/domain"
)

type Config struct {
	Harness  HarnessConfig  `yaml:"harness"`
	Forge    ForgeConfig    `yaml:"forge"`
	Git      GitConfig      `yaml:"git"`
	Polling  PollingConfig  `yaml:"polling"`
	Behavior BehaviorConfig `yaml:"behavior"`
	StateDB  string         `yaml:"state_db"`

	StateRetention time.Duration `yaml:"state_retention"`
}

type HarnessConfig struct {
	Type  string      `yaml:"type"`
	Herdr HerdrConfig `yaml:"herdr"`
}

type HerdrConfig struct {
	HCBin          string        `yaml:"hc_bin"`
	Template       string        `yaml:"template"`
	AttachToSpace  bool          `yaml:"attach_to_space"`
	CommandTimeout time.Duration `yaml:"command_timeout"`
	SendTimeout    time.Duration `yaml:"send_timeout"`
}

type GitConfig struct {
	Timeout time.Duration `yaml:"timeout"`
}

type ForgeConfig struct {
	GitLab GitLabConfig `yaml:"gitlab"`
}

type GitLabConfig struct {
	Hosts                     []GitLabHostConfig `yaml:"hosts"`
	IgnoredBranches           []string           `yaml:"ignored_branches"`
	IgnoredAuthors            []string           `yaml:"ignored_authors"`
	AllowedAuthors            []string           `yaml:"allowed_authors"`
	MinAuthorAccessLevel      string             `yaml:"min_author_access_level"`
	IgnoreResolvedDiscussions bool               `yaml:"ignore_resolved_discussions"`
	RequestTimeout            time.Duration      `yaml:"request_timeout"`
}

type GitLabHostConfig struct {
	Host         string `yaml:"host"`
	TokenEnv     string `yaml:"token_env"`
	TokenCommand string `yaml:"token_command"`
}

type PollingConfig struct {
	WorkspaceReconcile  time.Duration `yaml:"workspace_reconcile"`
	MRDiscoveryInterval time.Duration `yaml:"mr_discovery_interval"`
	MRWatchInterval     time.Duration `yaml:"mr_watch_interval"`
	DebounceWindow      time.Duration `yaml:"debounce_window"`
	SubmitGraceWindow   time.Duration `yaml:"submit_grace_window"`
	MaxBatchWait        time.Duration `yaml:"max_batch_wait"`
}

type BehaviorConfig struct {
	OnWorkspaceOpenBacklog  string `yaml:"on_workspace_open_backlog"`
	RequireCleanTreeOnSpawn bool   `yaml:"require_clean_tree_on_spawn"`
	OnlyAuthoredMRs         bool   `yaml:"only_authored_mrs"`
	PromptTemplateFile      string `yaml:"prompt_template_file"`
	EnableDesktopNotify     bool   `yaml:"enable_desktop_notify"`
}

func DefaultConfigPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve user config dir: %w", err)
	}
	return filepath.Join(dir, "mr-fixer", "config.yaml"), nil
}

func DefaultStateDBPath() (string, error) {
	if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
		return filepath.Join(xdg, "mr-fixer", "state.db"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home dir: %w", err)
	}
	return filepath.Join(home, ".local", "state", "mr-fixer", "state.db"), nil
}

func Default() Config {
	stateDB, _ := DefaultStateDBPath()
	return Config{
		Harness: HarnessConfig{
			Type: "herdr",
			Herdr: HerdrConfig{
				HCBin:          "hc",
				Template:       "mr-fixer",
				AttachToSpace:  true,
				CommandTimeout: 30 * time.Second,
				SendTimeout:    2 * time.Minute,
			},
		},
		Forge: ForgeConfig{
			GitLab: GitLabConfig{
				Hosts: []GitLabHostConfig{
					{
						Host:         "gitlab.com",
						TokenEnv:     "GITLAB_TOKEN",
						TokenCommand: "glab config get token --host {{.Host}}",
					},
				},
				IgnoredBranches:           []string{"main", "master", "develop"},
				IgnoredAuthors:            []string{},
				AllowedAuthors:            []string{},
				MinAuthorAccessLevel:      "developer",
				IgnoreResolvedDiscussions: true,
				RequestTimeout:            10 * time.Second,
			},
		},
		Git: GitConfig{Timeout: 15 * time.Second},
		Polling: PollingConfig{
			WorkspaceReconcile:  15 * time.Second,
			MRDiscoveryInterval: 60 * time.Second,
			MRWatchInterval:     25 * time.Second,
			DebounceWindow:      90 * time.Second,
			SubmitGraceWindow:   15 * time.Second,
			MaxBatchWait:        5 * time.Minute,
		},
		Behavior: BehaviorConfig{
			OnWorkspaceOpenBacklog:  "process",
			RequireCleanTreeOnSpawn: true,
			OnlyAuthoredMRs:         true,
			EnableDesktopNotify:     true,
		},
		StateDB:        stateDB,
		StateRetention: 30 * 24 * time.Hour,
	}
}

func Load(path string) (Config, error) {
	cfg := Default()
	if path == "" {
		defaultPath, err := DefaultConfigPath()
		if err != nil {
			return cfg, err
		}
		path = defaultPath
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, cfg.Validate()
		}
		return cfg, fmt.Errorf("read config %s: %w", path, err)
	}

	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return cfg, fmt.Errorf("parse config %s: %w", path, err)
	}

	cfg.expandHomePaths()
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func (c *Config) expandHomePaths() {
	if c.StateDB != "" && strings.HasPrefix(c.StateDB, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			c.StateDB = filepath.Join(home, c.StateDB[2:])
		}
	}
	if c.Behavior.PromptTemplateFile != "" && strings.HasPrefix(c.Behavior.PromptTemplateFile, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			c.Behavior.PromptTemplateFile = filepath.Join(home, c.Behavior.PromptTemplateFile[2:])
		}
	}
}

func (c Config) Validate() error {
	if c.Harness.Type == "" {
		return errors.New("harness.type must not be empty")
	}
	if c.Harness.Type == "herdr" {
		if c.Harness.Herdr.HCBin == "" {
			return errors.New("harness.herdr.hc_bin must not be empty")
		}
		if c.Harness.Herdr.Template == "" {
			return errors.New("harness.herdr.template must not be empty")
		}
		if c.Harness.Herdr.CommandTimeout <= 0 || c.Harness.Herdr.SendTimeout <= 0 {
			return errors.New("harness.herdr.command_timeout and send_timeout must be positive")
		}
	}
	if len(c.Forge.GitLab.Hosts) == 0 {
		return errors.New("forge.gitlab.hosts must contain at least one host")
	}
	for _, h := range c.Forge.GitLab.Hosts {
		if strings.TrimSpace(h.Host) == "" {
			return errors.New("forge.gitlab.hosts[].host must not be empty")
		}
	}
	if _, ok := domain.ParseAccessLevel(c.Forge.GitLab.MinAuthorAccessLevel); !ok {
		return fmt.Errorf("invalid forge.gitlab.min_author_access_level: %q", c.Forge.GitLab.MinAuthorAccessLevel)
	}
	if c.Git.Timeout <= 0 {
		return errors.New("git.timeout must be positive")
	}
	if c.Polling.WorkspaceReconcile <= 0 || c.Polling.MRDiscoveryInterval <= 0 || c.Polling.MRWatchInterval <= 0 {
		return errors.New("polling intervals must be positive")
	}
	if c.Polling.DebounceWindow < 0 || c.Polling.SubmitGraceWindow < 0 || c.Polling.MaxBatchWait <= 0 {
		return errors.New("polling batch durations are invalid")
	}
	if c.Polling.MaxBatchWait < c.Polling.DebounceWindow {
		return errors.New("polling.max_batch_wait must be >= polling.debounce_window")
	}
	if c.Polling.SubmitGraceWindow > c.Polling.DebounceWindow {
		return errors.New("polling.submit_grace_window must be <= polling.debounce_window")
	}
	switch c.Behavior.OnWorkspaceOpenBacklog {
	case "process", "ignore_existing":
	default:
		return fmt.Errorf("invalid behavior.on_workspace_open_backlog: %q", c.Behavior.OnWorkspaceOpenBacklog)
	}
	if c.StateDB == "" {
		return errors.New("state_db must not be empty")
	}
	if c.StateRetention <= 0 {
		return errors.New("state_retention must be positive")
	}
	return nil
}

func (g GitLabConfig) MinAuthorLevel() domain.AccessLevel {
	level, _ := domain.ParseAccessLevel(g.MinAuthorAccessLevel)
	return level
}

func (c Config) MarshalYAMLString() (string, error) {
	out, err := yaml.Marshal(c)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

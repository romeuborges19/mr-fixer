package gitlocal

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"strings"
	"time"

	"github.com/romeuborges19/mr-fixer/internal/domain"
	"github.com/romeuborges19/mr-fixer/internal/ports"
)

type Inspector struct {
	GitBin  string
	Timeout time.Duration
}

func NewInspector(timeout time.Duration) *Inspector {
	return &Inspector{GitBin: "git", Timeout: timeout}
}

func (g *Inspector) Inspect(ctx context.Context, dir string) (*domain.GitWorktree, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, nil
	}

	root, exitErr, err := g.runGit(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	if exitErr != nil || root == "" {
		return nil, nil
	}

	branch, exitErr, err := g.runGit(ctx, root, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return nil, err
	}
	if exitErr != nil || branch == "" {
		return nil, nil
	}

	remote, err := g.remote(ctx, root, "origin")
	if err != nil {
		return nil, err
	}
	if remote == nil {
		return nil, nil
	}

	upstream, err := g.remote(ctx, root, "upstream")
	if err != nil {
		return nil, err
	}

	headSHA, exitErr, err := g.runGit(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	if exitErr != nil {
		headSHA = ""
	}

	status, exitErr, err := g.runGit(ctx, root, "status", "--porcelain")
	if err != nil {
		return nil, err
	}
	if exitErr != nil {
		return nil, fmt.Errorf("git status in %s: %w: %s", root, exitErr, strings.TrimSpace(string(exitErr.Stderr)))
	}

	return &domain.GitWorktree{
		Root:     root,
		Branch:   branch,
		HeadSHA:  headSHA,
		Dirty:    status != "",
		Remote:   *remote,
		Upstream: upstream,
	}, nil
}

func (g *Inspector) Diagnose(ctx context.Context) []ports.Diagnostic {
	version, exitErr, err := g.runGit(ctx, ".", "--version")
	if err == nil && exitErr != nil {
		err = fmt.Errorf("git --version: %w: %s", exitErr, strings.TrimSpace(string(exitErr.Stderr)))
	}
	return []ports.Diagnostic{{Name: "git", Detail: version, Err: err}}
}

func (g *Inspector) remote(ctx context.Context, root, name string) (*domain.RepoRemote, error) {
	raw, exitErr, err := g.runGit(ctx, root, "remote", "get-url", name)
	if err != nil {
		return nil, err
	}
	if exitErr != nil {
		return nil, nil
	}
	remote, err := ParseRemoteURL(raw)
	if err != nil {
		return nil, nil
	}
	return &remote, nil
}

func (g *Inspector) runGit(ctx context.Context, dir string, args ...string) (string, *exec.ExitError, error) {
	bin := g.GitBin
	if bin == "" {
		bin = "git"
	}
	ctx, cancel := context.WithTimeout(ctx, g.Timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, append([]string{"-C", dir}, args...)...)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err == nil {
		return strings.TrimSpace(string(out)), nil, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", nil, fmt.Errorf("git %s in %s: %w", strings.Join(args, " "), dir, ctxErr)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.Exited() {
		return "", exitErr, nil
	}
	return "", nil, fmt.Errorf("git %s in %s: %w", strings.Join(args, " "), dir, err)
}

func ParseRemoteURL(raw string) (domain.RepoRemote, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return domain.RepoRemote{}, fmt.Errorf("empty remote url")
	}

	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return domain.RepoRemote{}, fmt.Errorf("parse url %q: %w", s, err)
		}
		host := strings.ToLower(u.Hostname())
		path := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
		if host == "" || path == "" {
			return domain.RepoRemote{}, fmt.Errorf("incomplete remote url %q", s)
		}
		return domain.RepoRemote{Host: host, ProjectPath: path}, nil
	}

	colon := strings.IndexByte(s, ':')
	if colon <= 0 {
		return domain.RepoRemote{}, fmt.Errorf("unsupported remote url %q", s)
	}
	hostPart := s[:colon]
	if at := strings.LastIndexByte(hostPart, '@'); at >= 0 {
		hostPart = hostPart[at+1:]
	}
	host := strings.ToLower(strings.TrimSpace(hostPart))
	path := strings.TrimSuffix(strings.Trim(s[colon+1:], "/"), ".git")
	if host == "" || path == "" {
		return domain.RepoRemote{}, fmt.Errorf("incomplete scp remote url %q", s)
	}
	return domain.RepoRemote{Host: host, ProjectPath: path}, nil
}

package gitlocal

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os/exec"
	"strings"

	"github.com/romeuborges19/mr-fixer/internal/domain"
)

type Inspector struct {
	GitBin string
}

func NewInspector() *Inspector {
	return &Inspector{GitBin: "git"}
}

func (g *Inspector) Inspect(ctx context.Context, dir string) (*domain.GitWorktree, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, nil
	}

	root, ok, err := g.runGitOptional(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	if !ok || root == "" {
		return nil, nil
	}

	branch, ok, err := g.runGitOptional(ctx, root, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return nil, err
	}
	if !ok || branch == "" {
		return nil, nil
	}

	rawRemote, ok, err := g.runGitOptional(ctx, root, "remote", "get-url", "origin")
	if err != nil {
		return nil, err
	}
	if !ok || rawRemote == "" {
		return nil, nil
	}

	remote, err := ParseRemoteURL(rawRemote)
	if err != nil {
		return nil, nil
	}

	headSHA, _, err := g.runGitOptional(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}

	statusOut, err := g.runGit(ctx, root, "status", "--porcelain")
	if err != nil {
		return nil, err
	}
	trimmedStatus := strings.TrimSpace(statusOut)

	return &domain.GitWorktree{
		Root:         root,
		Branch:       branch,
		HeadSHA:      headSHA,
		Dirty:        trimmedStatus != "",
		DirtySummary: trimmedStatus,
		Remote:       remote,
	}, nil
}

func (g *Inspector) runGit(ctx context.Context, dir string, args ...string) (string, error) {
	bin := g.GitBin
	if bin == "" {
		bin = "git"
	}
	fullArgs := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, bin, fullArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s in %s: %w: %s", strings.Join(args, " "), dir, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func (g *Inspector) runGitOptional(ctx context.Context, dir string, args ...string) (string, bool, error) {
	bin := g.GitBin
	if bin == "" {
		bin = "git"
	}
	fullArgs := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, bin, fullArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		if _, ok := err.(*exec.ExitError); ok {
			return "", false, nil
		}
		return "", false, fmt.Errorf("git %s in %s: %w", strings.Join(args, " "), dir, err)
	}
	return strings.TrimSpace(stdout.String()), true, nil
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

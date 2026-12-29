package gitlocal

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseRemoteURL(t *testing.T) {
	cases := []struct {
		raw      string
		wantHost string
		wantPath string
	}{
		{
			raw:      "git@gitlab.example.com:org/group/my-service.git",
			wantHost: "gitlab.example.com",
			wantPath: "org/group/my-service",
		},
		{
			raw:      "ssh://git@gitlab.example.com:2222/group/sub/repo.git",
			wantHost: "gitlab.example.com",
			wantPath: "group/sub/repo",
		},
		{
			raw:      "https://GitLab.com/org/repo.git",
			wantHost: "gitlab.com",
			wantPath: "org/repo",
		},
		{
			raw:      "https://gitlab.com/org/repo",
			wantHost: "gitlab.com",
			wantPath: "org/repo",
		},
	}

	for _, tc := range cases {
		got, err := ParseRemoteURL(tc.raw)
		if err != nil {
			t.Fatalf("ParseRemoteURL(%q) error: %v", tc.raw, err)
		}
		if got.Host != tc.wantHost || got.ProjectPath != tc.wantPath {
			t.Fatalf("ParseRemoteURL(%q) = %+v, want %s / %s", tc.raw, got, tc.wantHost, tc.wantPath)
		}
	}
}

func TestInspectGitRepo(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}

	run("init", "-b", "feat-login")
	run("config", "user.email", "dev@example.com")
	run("config", "user.name", "Dev")
	run("remote", "add", "origin", "git@gitlab.example.com:team/app.git")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "main.go")
	run("commit", "-m", "init")

	inspector := NewInspector(10 * time.Second)
	wt, err := inspector.Inspect(context.Background(), dir)
	if err != nil {
		t.Fatalf("Inspect error: %v", err)
	}
	if wt == nil {
		t.Fatal("expected worktree, got nil")
	}
	if wt.Branch != "feat-login" {
		t.Fatalf("expected branch feat-login, got %q", wt.Branch)
	}
	if wt.Upstream != nil {
		t.Fatalf("expected no upstream, got %+v", wt.Upstream)
	}
	if wt.Dirty {
		t.Fatal("expected clean worktree")
	}
	if wt.Remote.Host != "gitlab.example.com" || wt.Remote.ProjectPath != "team/app" {
		t.Fatalf("unexpected remote: %+v", wt.Remote)
	}

	if err := os.WriteFile(filepath.Join(dir, "dirty.txt"), []byte("wip"), 0o644); err != nil {
		t.Fatal(err)
	}
	wt, err = inspector.Inspect(context.Background(), dir)
	if err != nil {
		t.Fatalf("Inspect dirty error: %v", err)
	}
	if !wt.Dirty {
		t.Fatal("expected dirty worktree")
	}

	run("remote", "add", "upstream", "https://gitlab.example.com/source/app.git")
	wt, err = inspector.Inspect(context.Background(), dir)
	if err != nil {
		t.Fatalf("Inspect upstream error: %v", err)
	}
	if wt.Upstream == nil || wt.Upstream.ProjectPath != "source/app" {
		t.Fatalf("unexpected upstream: %+v", wt.Upstream)
	}

	run("remote", "set-url", "upstream", "/local/path")
	wt, err = inspector.Inspect(context.Background(), dir)
	if err != nil || wt.Upstream != nil {
		t.Fatalf("expected unparsable upstream to be nil: %+v %v", wt, err)
	}
}

func TestInspectNonGitDirReturnsNil(t *testing.T) {
	inspector := NewInspector(10 * time.Second)
	wt, err := inspector.Inspect(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if wt != nil {
		t.Fatalf("expected nil for non-git dir, got %+v", wt)
	}
}

func TestInspectKilledGitIsAnError(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "git")
	cases := map[string]string{
		"timeout": "#!/bin/sh\nexec sleep 5\n",
		"signal":  "#!/bin/sh\nkill -9 $$\n",
	}
	for name, script := range cases {
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		inspector := &Inspector{GitBin: bin, Timeout: 200 * time.Millisecond}
		wt, err := inspector.Inspect(context.Background(), t.TempDir())
		if err == nil || wt != nil {
			t.Fatalf("%s: expected error, got %+v %v", name, wt, err)
		}
	}
}

func TestDiagnose(t *testing.T) {
	got := NewInspector(10 * time.Second).Diagnose(context.Background())
	if len(got) != 1 || got[0].Name != "git" || got[0].Err != nil || !strings.HasPrefix(got[0].Detail, "git version") {
		t.Fatalf("unexpected diagnostics: %+v", got)
	}
	got = (&Inspector{GitBin: "missing-git-binary", Timeout: time.Second}).Diagnose(context.Background())
	if len(got) != 1 || got[0].Err == nil {
		t.Fatalf("expected error: %+v", got)
	}
}

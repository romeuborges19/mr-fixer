package notify

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestNotify(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	ctx := context.Background()
	enabled := NewDesktop(true, nil)
	disabled := NewDesktop(false, nil)

	if err := disabled.Notify(ctx, "t", "b"); err != nil || len(disabled.Diagnose(ctx)) != 0 {
		t.Fatalf("disabled notifier: %v", err)
	}
	if err := enabled.Notify(ctx, "t", "b"); err == nil {
		t.Fatal("expected error for missing notify-send")
	}
	if got := enabled.Diagnose(ctx); len(got) != 1 || got[0].Err == nil {
		t.Fatalf("unexpected diagnostics: %+v", got)
	}

	bin := filepath.Join(dir, "notify-send")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n[ \"$1\" = -- ]\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := enabled.Notify(ctx, "-t", "b"); err != nil {
		t.Fatalf("notify: %v", err)
	}
	if got := enabled.Diagnose(ctx); len(got) != 1 || got[0].Err != nil || got[0].Detail != bin {
		t.Fatalf("unexpected diagnostics: %+v", got)
	}

	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := enabled.Notify(ctx, "t", "b"); err == nil {
		t.Fatal("expected error for failing notify-send")
	}
}

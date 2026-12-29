package notify

import (
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"time"

	"github.com/romeuborges19/mr-fixer/internal/ports"
)

type DesktopNotifier struct {
	Enabled bool
	Logger  *slog.Logger
}

func NewDesktop(enabled bool, logger *slog.Logger) *DesktopNotifier {
	return &DesktopNotifier{Enabled: enabled, Logger: logger}
}

func (n *DesktopNotifier) Notify(ctx context.Context, title string, body string) error {
	if n.Logger != nil {
		n.Logger.Info("notification", "title", title, "body", body)
	}
	if !n.Enabled {
		return nil
	}
	bin, err := n.binary()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, bin, "--", title, body)
	cmd.WaitDelay = time.Second
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("notify-send: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (n *DesktopNotifier) Diagnose(context.Context) []ports.Diagnostic {
	if !n.Enabled {
		return nil
	}
	bin, err := n.binary()
	return []ports.Diagnostic{{Name: "notify-send", Detail: bin, Err: err}}
}

func (n *DesktopNotifier) binary() (string, error) {
	bin, err := exec.LookPath("notify-send")
	if err != nil {
		return "", fmt.Errorf("find notify-send: %w", err)
	}
	return bin, nil
}

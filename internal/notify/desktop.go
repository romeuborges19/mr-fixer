package notify

import (
	"context"
	"log/slog"
	"os/exec"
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
	bin, err := exec.LookPath("notify-send")
	if err != nil {
		return nil
	}
	cmd := exec.CommandContext(ctx, bin, title, body)
	_ = cmd.Run()
	return nil
}

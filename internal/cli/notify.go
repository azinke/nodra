package cli

import (
	"context"
	"fmt"
	"os/exec"
	"time"

	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/engine"
)

func (app *application) notifyRun(mode string, result engine.RunResult) {
	if result.ID == "" {
		return
	}
	switch mode {
	case "bell":
		if ui.IsTerminal(app.options.Stderr) {
			_, _ = fmt.Fprint(app.options.Stderr, "\a")
		}
	case "desktop":
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, "notify-send", "--", "Nodra", fmt.Sprintf("Run %.8s: %s", result.ID, result.Outcome))
		if err := command.Run(); err != nil {
			_, _ = fmt.Fprintln(app.options.Stderr, "Nodra desktop notification unavailable:", err)
		}
	}
}

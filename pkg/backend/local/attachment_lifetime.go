package local

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/liveattach"
)

type processAttachmentCleanup struct {
	waiting  *liveattach.Registration
	retained bool
}

// Stop admitting attachments before the command's process group is cleaned up.
// Retained shells run in their own sessions and may still use the workspace.
func beginProcessAttachmentCleanup(attachment *liveattach.Registration, keep bool) processAttachmentCleanup {
	if attachment == nil {
		return processAttachmentCleanup{}
	}
	if keep {
		return processAttachmentCleanup{waiting: attachment, retained: attachment.Seal()}
	}
	// Start shell cleanup immediately, but do not delay foreground cleanup
	// while a shell stops or drains terminal output.
	attachment.Cancel()
	return processAttachmentCleanup{waiting: attachment}
}

func (cleanup processAttachmentCleanup) finish(ctx context.Context, exitCode int, failureShellWait time.Duration, output io.Writer, infraErr error) (interrupted bool, err error) {
	var shellErr error
	if cleanup.waiting != nil {
		if infraErr != nil {
			shellErr = cleanup.waiting.Retire()
		} else {
			if cleanup.retained && exitCode != 0 && failureShellWait > 0 {
				deadline := time.AfterFunc(failureShellWait, cleanup.waiting.Cancel)
				defer deadline.Stop()
				if output != nil {
					_, _ = fmt.Fprintf(output, "Command failed. Exit the attached shells to continue. The pause expires after %s.\n", failureShellWait)
				}
			}
			shellErr = cleanup.waiting.Wait()
			interrupted = cleanup.retained && ctx.Err() != nil
		}
	}
	if shellErr != nil {
		infraErr = errors.Join(infraErr, engine.ErrWorkspaceBusy, shellErr)
	}
	return interrupted, infraErr
}

package cli

import (
	"errors"
	"strings"

	"github.com/spf13/cobra"
)

type environmentStopRequest struct {
	name       string
	runID      string
	generation string
}

func (app *application) environmentCommand() *cobra.Command {
	env := &cobra.Command{Use: "env", Short: "Manage workflow environments"}
	stop := &cobra.Command{
		Use:         "stop NAME RUN-ID",
		Short:       "Run an environment's stop jobs from a retained run",
		Args:        cobra.ExactArgs(2),
		Annotations: map[string]string{"workflow-help": "true", "run-report": "true"},
		Example:     "  nod env stop review/example a13b72d9",
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(args[0]) == "" || strings.TrimSpace(args[1]) == "" {
				return app.failure(errors.New("environment stop requires a name and retained run ID"), true)
			}
			generation, _ := cmd.Flags().GetString("timer-generation")
			return app.workflowCommand(cmd, "run", nil, environmentStopRequest{name: args[0], runID: args[1], generation: generation})
		},
	}
	addWorkflowFlags(stop, "stop")
	stop.Flags().String("timer-generation", "", "Claim a due environment generation")
	_ = stop.Flags().MarkHidden("timer-generation")
	env.AddCommand(stop, app.reapEnvironmentsCommand())
	return env
}

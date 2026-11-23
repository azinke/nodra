package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

type environmentStopRequest struct {
	name       string
	runID      string
	generation string
}

var environmentStopIncompatibleFlags = []string{
	"stage", "job-pattern", "job-regex", "exclude", "from", "until",
	"watch", "watch-content", "watch-interval", "approve", "retry", "reuse-from", "rerun", "no-deps",
	"supersession-ref", "supersession-commit",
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
			generation, _ := cmd.Flags().GetString("timer-generation")
			return app.workflowCommand(cmd, "run", nil, &environmentStopRequest{name: args[0], runID: args[1], generation: generation})
		},
	}
	addWorkflowFlags(stop, "run")
	for _, name := range environmentStopIncompatibleFlags {
		_ = stop.Flags().MarkHidden(name)
	}
	_ = stop.Flags().MarkHidden("retry-from")
	_ = stop.Flags().MarkHidden("no-supersession")
	stop.Flags().String("timer-generation", "", "Claim a due environment generation")
	_ = stop.Flags().MarkHidden("timer-generation")
	env.AddCommand(stop, app.reapEnvironmentsCommand())
	return env
}

func environmentStopOptions(cmd *cobra.Command, selected []string, request *environmentStopRequest) (environmentStopRequest, error) {
	var stop environmentStopRequest
	legacy := cmd.Flags().Changed("stop-environment")
	if request != nil {
		if legacy {
			return stop, errors.New("specify the environment and run as arguments to nod env stop")
		}
		stop = *request
	} else if legacy {
		stop.name, _ = cmd.Flags().GetString("stop-environment")
		stop.runID, _ = cmd.Flags().GetString("retry-from")
	} else {
		return stop, nil
	}
	if strings.TrimSpace(stop.name) == "" || strings.TrimSpace(stop.runID) == "" {
		return stop, errors.New("environment stop requires a name and retained run ID")
	}
	if len(selected) > 0 || !legacy && cmd.Flags().Changed("retry-from") {
		return stop, errors.New("environment stop selects its own jobs and source run")
	}
	for _, flag := range environmentStopIncompatibleFlags {
		if cmd.Flags().Changed(flag) {
			return stop, fmt.Errorf("environment stop cannot be combined with --%s", flag)
		}
	}
	return stop, nil
}

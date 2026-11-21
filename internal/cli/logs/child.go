package logs

import (
	"fmt"

	"github.com/azinke/nodra/pkg/engine"
)

func attachChildPlan(plan *engine.PlanSnapshot, path []string, child *engine.PlanSnapshot) error {
	for index := range plan.Jobs {
		job := &plan.Jobs[index]
		if job.ID != path[0] {
			continue
		}
		if len(path) == 1 {
			job.Child, job.Deferred = child, false
			return nil
		}
		if job.Child == nil {
			return fmt.Errorf("parent trigger %q has no recorded child plan", job.ID)
		}
		return attachChildPlan(job.Child, path[1:], child)
	}
	return fmt.Errorf("child plan refers to unknown parent trigger %q", path[0])
}

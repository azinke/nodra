package local

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/azinke/nodra/pkg/workflow"
)

// RunJobActivity is the live, display-only state of a detached job.
type RunJobActivity struct {
	RunID     string `json:"run_id"`
	JobID     string `json:"job"`
	AttemptID string `json:"attempt_id,omitempty"`
	State     string `json:"state"`
}

func (activity RunJobActivity) file() string {
	return fmt.Sprintf("job-%x.json", sha256.Sum256([]byte(activity.RunID+activity.JobID)))
}

func (control *RunControl) SetJobActivity(activity RunJobActivity) error {
	if !validRunActivity(activity) {
		return errors.New("invalid live job activity")
	}
	return control.store.writePrivateState(controlPath(control.id, activity.file()), activity, false)
}

func (control *RunControl) ClearJobActivity(runID, jobID string) error {
	activity := RunJobActivity{RunID: runID, JobID: jobID}
	err := control.store.root.Remove(controlPath(control.id, activity.file()))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (store *Store) RunJobActivities(id string) ([]RunJobActivity, error) {
	if !workflow.ValidRunID(id) {
		return nil, errors.New("invalid active run ID")
	}
	entries, err := store.entries(controlPath(id, ""))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	results := make([]RunJobActivity, 0)
	for _, entry := range entries {
		digest, hasPrefix := strings.CutPrefix(entry.Name(), "job-")
		digest, hasSuffix := strings.CutSuffix(digest, ".json")
		if !hasPrefix || !hasSuffix || !validHex(digest, sha256.Size*2) {
			continue
		}
		file, err := store.open(controlPath(id, entry.Name()), os.O_RDONLY, false)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		const maxActivityBytes = 8 << 20
		data, err := io.ReadAll(io.LimitReader(file, maxActivityBytes+1))
		if err := errors.Join(err, file.Close()); err != nil {
			return nil, err
		}
		var activity RunJobActivity
		if len(data) > maxActivityBytes || json.Unmarshal(data, &activity) != nil ||
			!validRunActivity(activity) || activity.file() != entry.Name() {
			return nil, errors.New("invalid stored live job activity")
		}
		results = append(results, activity)
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].RunID == results[j].RunID {
			return results[i].JobID < results[j].JobID
		}
		return results[i].RunID < results[j].RunID
	})
	return results, nil
}

func validRunActivity(activity RunJobActivity) bool {
	if activity.JobID == "" || !workflow.ValidRunID(activity.RunID) {
		return false
	}
	switch activity.State {
	case "running":
		return validHex(activity.AttemptID, sha256.Size*2)
	case "manual", "optional":
		return activity.AttemptID == ""
	}
	return false
}

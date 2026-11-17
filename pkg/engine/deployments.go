package engine

import (
	"context"
	"errors"
	"strconv"
	"sync"
)

// LocalDeployments records local environment lifecycle operations in memory.
// It does not contact a hosting service, execute stop jobs, or schedule timers.
type LocalDeployments struct {
	mu      sync.Mutex
	records []DeploymentRecord
}

type DeploymentRecord struct {
	ID         string     `json:"id"`
	Deployment Deployment `json:"deployment"`
	Finished   bool       `json:"finished"`
	Result     JobResult  `json:"result"`
}

func NewLocalDeployments() *LocalDeployments { return &LocalDeployments{} }

func (provider *LocalDeployments) Start(ctx context.Context, deployment Deployment) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if deployment.Environment.OnStop != "" || deployment.Environment.AutoStopIn != 0 {
		return "", errors.New("local deployment records do not support stop jobs or auto-stop timers")
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	id := strconv.Itoa(len(provider.records) + 1)
	provider.records = append(provider.records, DeploymentRecord{ID: id, Deployment: deployment})
	return id, nil
}

func (provider *LocalDeployments) Finish(ctx context.Context, id string, result JobResult) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	for i := range provider.records {
		if provider.records[i].ID == id {
			if provider.records[i].Finished {
				return errors.New("deployment is already finished")
			}
			provider.records[i].Finished, provider.records[i].Result = true, result
			return nil
		}
	}
	return errors.New("unknown deployment")
}

func (provider *LocalDeployments) Records() []DeploymentRecord {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	return append([]DeploymentRecord(nil), provider.records...)
}

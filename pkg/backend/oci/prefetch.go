package oci

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/azinke/nodra/pkg/workflow"
)

type ImagePull struct {
	Runtime  string `json:"runtime"`
	Image    string `json:"image"`
	Platform string `json:"platform,omitempty"`
}

// Prefetch warms the configured runtime without running containers or resolving
// job secrets. A shared seen map avoids duplicate pulls across runner profiles.
func (backend *Backend) Prefetch(ctx context.Context, job workflow.Job, seen map[string]struct{}) ([]ImagePull, error) {
	if backend.offline {
		return nil, errors.New("cannot prefetch images in offline mode")
	}
	type request struct {
		image       ImagePull
		environment []string
	}
	var images []request
	var explicitEnvironment []string
	if backend.isolatesJobEnvironment() {
		explicitEnvironment = environmentList(backend.jobClientEnvironment(backend.environment))
	}
	add := func(command workflow.Command) {
		environment := explicitEnvironment
		if !backend.isolatesJobEnvironment() {
			variables := cloneEnvironment(backend.environment)
			for key, value := range job.Action.Env {
				setEnvironment(variables, key, strings.ReplaceAll(value, workflow.WorkspacePlaceholder, containerWorkspace))
			}
			for key, value := range command.Env {
				setEnvironment(variables, key, strings.ReplaceAll(value, workflow.WorkspacePlaceholder, containerWorkspace))
			}
			environment = environmentList(backend.jobClientEnvironment(variables))
		}
		image := command.Image
		if image == "" {
			image = job.Action.Image
			if command.ImageOptions == nil {
				command.ImageOptions = job.Action.ImageOptions
			}
		}
		if image == "" {
			image = backend.defaultImage
		}
		if image != "" {
			images = append(images, request{ImagePull{Image: image, Platform: backend.commandPlatform(command)}, environment})
		}
		for _, service := range job.Services {
			platform := service.Platform
			if platform == "" {
				platform = backend.platform
			}
			// Pulls happen before service-specific variables are applied.
			images = append(images, request{ImagePull{Image: service.Image, Platform: platform}, environment})
		}
	}
	if len(job.Steps) == 0 {
		add(job.Action)
	} else {
		for _, step := range job.Steps {
			add(step.Command)
		}
	}
	if job.Hooks != nil {
		for _, command := range job.Hooks.PreGetSources {
			add(command)
		}
		for _, command := range job.Hooks.PostGetSources {
			add(command)
		}
		for _, command := range job.Hooks.PreBuild {
			add(command)
		}
		for _, command := range job.Hooks.PostBuild {
			add(command)
		}
	}
	if len(images) == 0 {
		return nil, nil
	}
	runtime, err := backend.runtimePath()
	if err != nil {
		return nil, err
	}
	var pulled []ImagePull
	for _, request := range images {
		result := request.image
		key := runtime + "\x00" + strings.Join(request.environment, "\x00") + "\x00" + result.Platform + "\x00" + result.Image
		if _, exists := seen[key]; exists {
			continue
		}
		args := []string{"pull"}
		if result.Platform != "" {
			args = append(args, "--platform", result.Platform)
		}
		if err := backend.pullWithCredentials(ctx, runtime, result.Image, append(args, "--", result.Image), request.environment, nil); err != nil {
			return pulled, fmt.Errorf("pull image %q: %w", result.Image, errors.Join(ctx.Err(), err))
		}
		if seen != nil {
			seen[key] = struct{}{}
		}
		result.Runtime = runtime
		pulled = append(pulled, result)
	}
	return pulled, nil
}

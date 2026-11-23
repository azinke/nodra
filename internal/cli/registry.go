package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/backend/oci"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/registry"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/spf13/cobra"
)

func (app *application) registryCommand() *cobra.Command {
	command := &cobra.Command{
		Use: "registry", Short: "Run a local OCI image registry",
		Long: "Run a persistent local OCI image registry. See nodra-registry(1) for setup and workflow examples.",
	}
	var options registry.Options
	serve := &cobra.Command{
		Use: "serve", Short: "Serve a loopback OCI registry until interrupted", Args: cobra.NoArgs,
		Long: "Serve an HTTP registry on loopback using Podman or Docker. Images persist in the runtime's named volume. " +
			"Use nod run --registry HOST:PORT to pass the endpoint to jobs. See nodra-registry(1).",
		Example: "  nod registry serve\n  nod registry serve --listen 127.0.0.1:5001 --volume project-images",
		RunE: func(cmd *cobra.Command, _ []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			operatorEnv := app.ociRuntimeEnvironment(app.executionEnvironment(effective.Settings, nil))
			runtimePath, err := oci.FindRuntime(options.Runtime, operatorEnv["PATH"])
			if err != nil {
				return app.failure(err, false)
			}
			options.Runtime, err = filepath.Abs(runtimePath)
			if err != nil {
				return app.failure(err, false)
			}
			options.Environment = make([]string, 0, len(operatorEnv))
			for name, value := range operatorEnv {
				options.Environment = append(options.Environment, name+"="+value)
			}
			sort.Strings(options.Environment)
			options.Offline = options.Offline || effective.Settings.Offline
			if options.Volume == "" {
				options.Volume = registry.DefaultVolume
			}
			options.Log = app.options.Stderr
			options.Ready = func(endpoint string) {
				fmt.Fprintf(app.options.Stderr, "Serving OCI registry at %s (press Ctrl+C to stop)\n", endpoint)
				app.outcome.Data = ui.RegistryServe{Endpoint: endpoint, Volume: options.Volume}
			}
			if err := registry.Serve(cmd.Context(), options); err != nil {
				return app.failure(err, errors.Is(err, registry.ErrInvalidOptions))
			}
			return nil
		},
	}
	serve.Flags().StringVar(&options.Listen, "listen", registry.DefaultListen, "Loopback address and port")
	serve.Flags().StringVar(&options.Runtime, "runtime", "", "OCI executable (default: podman then docker)")
	serve.Flags().StringVar(&options.Image, "image", registry.DefaultImage, "Distribution image to serve")
	serve.Flags().StringVar(&options.Volume, "volume", registry.DefaultVolume, "Persistent OCI volume name")
	serve.Flags().BoolVar(&options.Offline, "offline", false, "Use a locally cached registry image")
	command.AddCommand(serve)
	return command
}

type registryCredentialSources struct {
	UserEnv     string
	PasswordEnv string
}

func registryCredentials(cmd *cobra.Command, hasEndpoint bool) (*registryCredentialSources, error) {
	if !cmd.Flags().Changed("registry-user-env") && !cmd.Flags().Changed("registry-password-env") {
		return nil, nil
	}
	user, _ := cmd.Flags().GetString("registry-user-env")
	password, _ := cmd.Flags().GetString("registry-password-env")
	if !hasEndpoint || !secret.ValidEnvName(user) || !secret.ValidEnvName(password) {
		return nil, errors.New("registry credentials require --registry, --registry-user-env NAME and --registry-password-env NAME")
	}
	return &registryCredentialSources{UserEnv: user, PasswordEnv: password}, nil
}

type registryVariableProvider struct {
	base engine.VariableProvider
	load func() (map[string]engine.RuntimeVariable, error)
}

func (provider registryVariableProvider) Variables(ctx context.Context, request engine.VariableRequest) (map[string]engine.RuntimeVariable, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	credentials, err := provider.load()
	if err != nil {
		return nil, err
	}
	var existing map[string]engine.RuntimeVariable
	if provider.base != nil {
		existing, err = provider.base.Variables(ctx, request)
		if err != nil {
			return nil, err
		}
	}
	result := make(map[string]engine.RuntimeVariable, len(existing)+len(credentials))
	for name, value := range existing {
		if _, replaced := credentials[strings.ToUpper(name)]; !replaced {
			result[name] = value
		}
	}
	for name, value := range credentials {
		result[name] = value
	}
	return result, nil
}

func (app *application) registryCredentialProvider(base engine.VariableProvider, sources registryCredentialSources, gitlab bool) engine.VariableProvider {
	load := sync.OnceValues(func() (map[string]engine.RuntimeVariable, error) {
		read := func(env string) (engine.RuntimeVariable, error) {
			text, exists := app.options.LookupEnv(env)
			if !exists || text == "" || len(text) > 10000 || strings.ContainsRune(text, 0) {
				return engine.RuntimeVariable{}, fmt.Errorf("registry credential environment variable %q is unset, empty or invalid", env)
			}
			value, err := secret.NewValue([]byte(text))
			return engine.RuntimeVariable{Value: value}, err
		}
		user, err := read(sources.UserEnv)
		if err != nil {
			return nil, err
		}
		password, err := read(sources.PasswordEnv)
		if err != nil {
			return nil, err
		}
		result := map[string]engine.RuntimeVariable{"NODRA_REGISTRY_USER": user, "NODRA_REGISTRY_PASSWORD": password}
		if gitlab {
			result["CI_REGISTRY_USER"], result["CI_REGISTRY_PASSWORD"] = user, password
		}
		return result, nil
	})
	return registryVariableProvider{base: base, load: load}
}

func registryVariables(cmd *cobra.Command, project, workspace string, gitlab bool) (map[string]string, error) {
	endpoint, err := cmd.Flags().GetString("registry")
	if err != nil {
		return nil, err
	}
	repository, err := cmd.Flags().GetString("registry-image")
	if err != nil {
		return nil, err
	}
	if endpoint == "" {
		if cmd.Flags().Changed("registry") || cmd.Flags().Changed("registry-image") {
			return nil, errors.New("--registry requires a host:port address")
		}
		return nil, nil
	}
	address, err := registry.Endpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if repository == "" {
		if cmd.Flags().Changed("registry-image") {
			return nil, errors.New("--registry-image requires a repository path")
		}
		repository = strings.ToLower(project)
		if repository == "" {
			repository = "local/" + strings.ToLower(filepath.Base(workspace))
		}
		if _, err := registry.ImageReference(address, repository); err != nil {
			repository = "local/workflow"
		}
	}
	image, err := registry.ImageReference(address, repository)
	if err != nil {
		return nil, err
	}
	result := map[string]string{"NODRA_REGISTRY": address, "NODRA_REGISTRY_IMAGE": image}
	if gitlab {
		result["CI_REGISTRY"], result["CI_REGISTRY_IMAGE"] = address, image
	}
	return result, nil
}

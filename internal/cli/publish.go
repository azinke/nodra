package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"time"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/engine"
	gitlabfrontend "github.com/azinke/nodra/pkg/frontend/gitlab"
	"github.com/azinke/nodra/pkg/publish"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/spf13/cobra"
)

type localPublish struct {
	store    *publish.Store
	server   *http.Server
	done     chan error
	endpoint string
	secret   secret.Value
}

func startLocalPublish(s settings.Settings, listen, token string) (*localPublish, error) {
	host, _, err := net.SplitHostPort(listen)
	address, addrErr := netip.ParseAddr(host)
	if err != nil || addrErr != nil || !address.IsLoopback() {
		return nil, errors.New("local publication requires a loopback listen address")
	}
	if token == "" {
		var key [32]byte
		if _, err := rand.Read(key[:]); err != nil {
			return nil, err
		}
		token = hex.EncodeToString(key[:])
		clear(key[:])
	}
	value, err := secret.NewValue([]byte(token))
	if err != nil {
		return nil, err
	}
	store, err := publish.Open(filepath.Join(s.StorageRoot, "publications", storeScope(s)[len("workspace:"):]))
	if err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, errors.Join(err, store.Close())
	}
	server := &http.Server{
		Handler: gitlabfrontend.LocalPublishHandler(store, token), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 5 * time.Minute, WriteTimeout: 5 * time.Minute, IdleTimeout: time.Minute,
	}
	session := &localPublish{
		store: store, server: server, done: make(chan error, 1),
		endpoint: "http://" + listener.Addr().String() + "/api/v4", secret: value,
	}
	go func() { session.done <- server.Serve(listener) }()
	return session, nil
}

func (session *localPublish) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := session.server.Shutdown(ctx)
	if err != nil {
		err = errors.Join(err, session.server.Close())
	}
	served := <-session.done
	if errors.Is(served, http.ErrServerClosed) {
		served = nil
	}
	return errors.Join(err, served, session.store.Close())
}

type publishVariables struct {
	source engine.VariableProvider
	value  secret.Value
}

func (provider publishVariables) Variables(ctx context.Context, request engine.VariableRequest) (map[string]engine.RuntimeVariable, error) {
	bindings := make(map[string]engine.RuntimeVariable, 2)
	if provider.source != nil {
		resolved, err := provider.source.Variables(ctx, request)
		if err != nil {
			return nil, err
		}
		for name, value := range resolved {
			bindings[name] = value
		}
	}
	bindings[gitlabfrontend.LocalPublishToken] = engine.RuntimeVariable{Value: provider.value}
	bindings["CI_JOB_TOKEN"] = engine.RuntimeVariable{Value: provider.value}
	return bindings, ctx.Err()
}

func (app *application) publishCommand() *cobra.Command {
	root := &cobra.Command{Use: "publish", Short: "Serve local release and package data"}
	serve := &cobra.Command{
		Use: "serve", Short: "Serve the local GitLab-compatible publication API", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			listen, _ := cmd.Flags().GetString("listen")
			tokenEnv, _ := cmd.Flags().GetString("token-env")
			if !secret.ValidEnvName(tokenEnv) {
				return app.failure(errors.New("--token-env requires an environment variable name"), true)
			}
			token, available := app.options.LookupEnv(tokenEnv)
			if !available || token == "" {
				return app.failure(errors.New("publication token environment variable is unset or empty"), true)
			}
			session, err := startLocalPublish(effective.Settings, listen, token)
			if err != nil {
				return app.failure(err, false)
			}
			_, _ = fmt.Fprintf(app.options.Stderr, "Serving local publications at %s\n", session.endpoint)
			select {
			case err = <-session.done:
				// Put the result back so Close owns normalizing and joining it.
				session.done <- err
			case <-cmd.Context().Done():
			}
			if err := session.Close(); err != nil {
				return app.failure(err, false)
			}
			return nil
		},
	}
	serve.Flags().String("listen", "127.0.0.1:8079", "Loopback listen address")
	serve.Flags().String("token-env", "NOD_PUBLISH_TOKEN", "Environment variable holding the local API token")
	root.AddCommand(serve)
	return root
}

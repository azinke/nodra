package cli

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/pages"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/spf13/cobra"
)

func (app *application) pagesCommand() *cobra.Command {
	command := &cobra.Command{
		Use: "pages", Short: "List, serve and remove local Pages deployments",
		Long: "Runs started with --pages deploy the publish directory of each succeeded Pages job. " +
			"The newest deployment per path prefix of a workspace is active; older ones are superseded.",
	}
	list := &cobra.Command{
		Use: "list", Short: "List the active Pages deployments of the workspace", Args: cobra.NoArgs,
		Aliases: []string{"ls"},
		RunE: func(cmd *cobra.Command, _ []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			store, err := app.openLogStore(effective.Settings.StorageRoot)
			if err != nil {
				return app.failure(err, false)
			}
			deployments, err := pages.List(store, storeScope(effective.Settings), store.Now())
			if err := errors.Join(err, store.Close()); err != nil {
				return app.failure(err, false)
			}
			app.outcome.Data = ui.PagesList{Deployments: pagesDeployments(deployments)}
			return nil
		},
	}
	remove := &cobra.Command{
		Use: "remove DEPLOYMENT-ID", Short: "Remove a Pages deployment using its ID or an unambiguous prefix",
		Args:    cobra.ExactArgs(1),
		Example: "  nod pages remove 1a2b3c4d",
		RunE: func(cmd *cobra.Command, args []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			store, err := storelocal.Open(effective.Settings.StorageRoot)
			if err != nil {
				return app.failure(err, false)
			}
			deployment, err := pages.Find(store, storeScope(effective.Settings), args[0], store.Now())
			if err == nil {
				err = pages.Remove(cmd.Context(), store, deployment)
			}
			if err := errors.Join(err, store.Close()); err != nil {
				invalid := errors.Is(err, storage.ErrNotFound) || errors.Is(err, storage.ErrAmbiguous) || errors.Is(err, storage.ErrInvalidID)
				return app.failure(err, invalid)
			}
			app.outcome.Data = ui.PagesRemoval{Removed: pagesDeployments([]pages.Deployment{deployment})}
			return nil
		},
	}
	command.AddCommand(list, app.pagesServeCommand(), remove, app.pagesPruneCommand())
	return command
}

func (app *application) pagesServeCommand() *cobra.Command {
	var listen, basePath, certFile, keyFile string
	var secure bool
	command := &cobra.Command{
		Use: "serve", Short: "Serve the active Pages deployments of the workspace over HTTP(S)",
		Long: "Serves the main deployment at the base path and each path-prefixed deployment below it, " +
			"following GitLab Pages resolution rules. New deployments are picked up without restarting. " +
			"--https uses an ephemeral self-signed certificate unless --cert and --key are given.",
		Args:    cobra.NoArgs,
		Example: "  nod pages serve\n  nod pages serve --listen 127.0.0.1:8443 --https\n  nod pages serve --base-path /project/",
		RunE: func(cmd *cobra.Command, _ []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			if (certFile == "") != (keyFile == "") {
				return app.failure(errors.New("--cert and --key must be given together"), true)
			}
			secure = secure || certFile != ""
			store, err := storelocal.Open(effective.Settings.StorageRoot)
			if err != nil {
				return app.failure(err, false)
			}
			serveErr := app.servePages(cmd.Context(), store, storeScope(effective.Settings), listen, basePath, secure, certFile, keyFile)
			if err := errors.Join(serveErr, store.Close()); err != nil {
				return app.failure(err, errors.Is(serveErr, errInvalidPagesServe))
			}
			return nil
		},
	}
	command.Flags().StringVar(&listen, "listen", "127.0.0.1:8080", "Listen address; port 0 picks a free port")
	command.Flags().StringVar(&basePath, "base-path", "/", "URL path under which the main deployment is served")
	command.Flags().BoolVar(&secure, "https", false, "Serve HTTPS with an ephemeral self-signed certificate")
	command.Flags().StringVar(&certFile, "cert", "", "PEM certificate file for HTTPS (with --key)")
	command.Flags().StringVar(&keyFile, "key", "", "PEM private key file for HTTPS (with --cert)")
	return command
}

var errInvalidPagesServe = errors.New("invalid pages serve request")

func (app *application) servePages(ctx context.Context, store *storelocal.Store, scope, listen, basePath string, secure bool, certFile, keyFile string) error {
	handler, err := pages.NewHandler(store, scope, basePath)
	if err != nil {
		return errors.Join(errInvalidPagesServe, err)
	}
	deployments, err := handler.Deployments(ctx)
	if err != nil {
		return err
	}
	if len(deployments) == 0 {
		return errors.Join(errInvalidPagesServe, errors.New("no Pages deployments for this workspace; run a Pages job with --pages first"))
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	scheme := "http"
	if secure {
		scheme = "https"
		config := &tls.Config{MinVersion: tls.VersionTLS12}
		if certFile != "" {
			certificate, err := tls.LoadX509KeyPair(certFile, keyFile)
			if err != nil {
				return errors.Join(err, listener.Close())
			}
			config.Certificates = []tls.Certificate{certificate}
		} else {
			certificate, err := selfSignedCertificate(listener.Addr())
			if err != nil {
				return errors.Join(err, listener.Close())
			}
			config.Certificates = []tls.Certificate{certificate}
		}
		listener = tls.NewListener(listener, config)
	}
	base, _ := pages.NormalizeBasePath(basePath)
	address := listener.Addr().(*net.TCPAddr)
	host := address.IP.String()
	if address.IP.IsUnspecified() || address.IP.IsLoopback() {
		host = "localhost"
	}
	location := (&url.URL{Scheme: scheme, Host: net.JoinHostPort(host, fmt.Sprint(address.Port)), Path: base}).String()
	fmt.Fprintf(app.options.Stderr, "Serving %d Pages deployment(s) at %s (press Ctrl+C to stop)\n", len(deployments), location)
	for _, deployment := range deployments {
		if deployment.PathPrefix != "" {
			fmt.Fprintf(app.options.Stderr, "  %s%s/\n", location, deployment.PathPrefix)
		}
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdown); err != nil {
		return err
	}
	if err := <-done; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	app.outcome.Data = ui.PagesServe{URL: location}
	return nil
}

func localPagesVariables(value string) (map[string]string, error) {
	parsed, err := url.Parse(value)
	if err != nil || !parsed.IsAbs() || parsed.Host == "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("--pages-url must be an absolute HTTP(S) URL without credentials, query, or fragment")
	}
	path := parsed.EscapedPath()
	if path == "" {
		path = "/"
	}
	basePath, err := pages.NormalizeBasePath(path)
	if err != nil {
		return nil, fmt.Errorf("invalid --pages-url path: %w", err)
	}
	parsed.Path = strings.TrimSuffix(basePath, "/")
	parsed.RawPath = ""
	return map[string]string{
		"CI_PAGES_URL":      parsed.String() + "/",
		"CI_PAGES_HOSTNAME": parsed.Hostname(),
	}, nil
}

// selfSignedCertificate creates an in-memory certificate for loopback names
// and the listen address. It is never written to disk or a trust store.
func selfSignedCertificate(address net.Addr) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "nod pages serve"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	if tcp, ok := address.(*net.TCPAddr); ok && !tcp.IP.IsUnspecified() && !tcp.IP.IsLoopback() {
		template.IPAddresses = append(template.IPAddresses, tcp.IP)
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

// pagesPruneCommand prunes expired deployments like storage prune --kind
// pages, then removes superseded deployments of every workspace.
func (app *application) pagesPruneCommand() *cobra.Command {
	command := app.storagePruneCommand("prune", []string{"pages"})
	command.Short = "Remove superseded and expired Pages deployments"
	prune := command.RunE
	command.RunE = func(cmd *cobra.Command, args []string) error {
		dryRun, err := cmd.Flags().GetBool("dry-run")
		if err != nil {
			return app.failure(fmt.Errorf("read Pages prune dry-run flag: %w", err), false)
		}
		if !dryRun {
			effective, err := settings.Load(app.settingsOptions(cmd))
			if err != nil {
				return app.failure(err, settings.IsInvalid(err))
			}
			store, err := storelocal.Open(effective.Settings.StorageRoot)
			if err != nil {
				return app.failure(err, false)
			}
			err = errors.Join(pages.EnsureGenerations(store, store.Now()), store.Close())
			if err != nil {
				return app.failure(err, false)
			}
		}
		if err := prune(cmd, args); err != nil {
			return err
		}
		result, ok := app.outcome.Data.(ui.StoragePrune)
		if !ok || result.Canceled {
			return nil
		}
		effective, err := settings.Load(app.settingsOptions(cmd))
		if err != nil {
			return app.failure(err, settings.IsInvalid(err))
		}
		store, err := storelocal.Open(effective.Settings.StorageRoot)
		if err != nil {
			return app.failure(err, false)
		}
		superseded, err := pages.Superseded(store, store.Now())
		if err == nil && !result.DryRun {
			now := store.Now()
			err = expireSuperseded(store, superseded, now)
			if err == nil {
				var additional storage.PruneResult
				additional, err = store.PruneSelected(store.Now(), storage.PruneOptions{Kinds: []string{"pages"}})
				if err == nil {
					result.ExpiredRecords += additional.ExpiredRecords
					result.OlderRecords += additional.OlderRecords
					result.ReclaimedBlobBytes += additional.ReclaimedBlobBytes
					result.ReclaimedBlobs += additional.ReclaimedBlobs
					for kind, count := range additional.RecordsByKind {
						result.RecordsByKind[kind] += count
					}
				}
			}
		}
		if err := errors.Join(err, store.Close()); err != nil {
			return app.failure(err, false)
		}
		result.SupersededRecords = len(superseded)
		app.outcome.Data = result
		return nil
	}
	return command
}

func expireSuperseded(store *storelocal.Store, superseded []pages.Deployment, now time.Time) error {
	for _, deployment := range superseded {
		if err := store.ExpireRecord(pages.Kind, deployment.ID, now); err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			return fmt.Errorf("expire superseded Pages deployment %s: %w", deployment.ID, err)
		}
	}
	return nil
}

// removeSupersededPages expires stale deployments after a run, then prunes
// expired Pages records without requiring an exclusive maintenance lease.
func removeSupersededPages(store *storelocal.Store, enabled bool) error {
	if !enabled {
		return nil
	}
	now := store.Now()
	if err := pages.EnsureGenerations(store, now); err != nil {
		return fmt.Errorf("record Pages generations before cleanup: %w", err)
	}
	if _, err := store.PruneSelected(now, storage.PruneOptions{Kinds: []string{pages.Kind}}); err != nil {
		return fmt.Errorf("prune expired Pages deployments: %w", err)
	}
	superseded, err := pages.Superseded(store, store.Now())
	if err != nil {
		return fmt.Errorf("list superseded Pages deployments: %w", err)
	}
	if err := expireSuperseded(store, superseded, store.Now()); err != nil {
		return err
	}
	if _, err := store.PruneSelected(store.Now(), storage.PruneOptions{Kinds: []string{pages.Kind}}); err != nil {
		return fmt.Errorf("prune superseded Pages deployments: %w", err)
	}
	return nil
}

func pagesDeployments(deployments []pages.Deployment) []ui.PagesDeployment {
	result := make([]ui.PagesDeployment, 0, len(deployments))
	for _, deployment := range deployments {
		result = append(result, ui.PagesDeployment{
			ID: deployment.ID, PathPrefix: deployment.PathPrefix, Publish: deployment.Publish,
			RunID: deployment.RunID, Job: deployment.Job, Attempt: deployment.Attempt,
			Files: deployment.Files, Bytes: deployment.Bytes, Created: deployment.Created,
			Expires: optionalTime(deployment.Expires),
		})
	}
	return result
}

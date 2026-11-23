// Package registry runs a local OCI Distribution registry through an OCI CLI.
package registry

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const DefaultListen = "127.0.0.1:5000"
const DefaultImage = "docker.io/library/registry:3"
const DefaultVolume = "nodra-registry"

type Options struct {
	Runtime     string
	Environment []string
	Listen      string
	Image       string
	Volume      string
	Offline     bool
	Log         io.Writer
	Ready       func(endpoint string)
}

var (
	ErrInvalidOptions = errors.New("invalid local registry options")
	registryHostname  = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9.-]*[a-zA-Z0-9])?$`)
	registryVolume    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{1,127}$`)
	repositoryPart    = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$`)
)

// Endpoint validates a Docker-compatible registry authority without credentials.
func Endpoint(address string) (string, error) {
	host, rawPort, err := net.SplitHostPort(address)
	port, portErr := strconv.ParseUint(rawPort, 10, 16)
	if err != nil || portErr != nil || port == 0 || host == "" || len(host) > 253 {
		return "", fmt.Errorf("%w: registry address must be a host and port", ErrInvalidOptions)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" {
			return "", fmt.Errorf("%w: registry address cannot contain an IP zone", ErrInvalidOptions)
		}
		host = ip.String()
	} else if !registryHostname.MatchString(host) || strings.Contains(host, "..") {
		return "", fmt.Errorf("%w: registry address contains an invalid hostname", ErrInvalidOptions)
	}
	return net.JoinHostPort(strings.ToLower(host), strconv.FormatUint(port, 10)), nil
}

// ImageReference combines an endpoint with a lowercase OCI repository path.
func ImageReference(endpoint, repository string) (string, error) {
	address, err := Endpoint(endpoint)
	if err != nil {
		return "", err
	}
	if repository == "" || len(address)+len(repository)+1 > 255 {
		return "", fmt.Errorf("%w: registry image requires an OCI repository path", ErrInvalidOptions)
	}
	for _, part := range strings.Split(repository, "/") {
		if !repositoryPart.MatchString(part) {
			return "", fmt.Errorf("%w: invalid OCI repository path %q", ErrInvalidOptions, repository)
		}
	}
	return address + "/" + repository, nil
}

// Serve runs Distribution in the foreground and removes its container on stop.
// The runtime's named volume retains repositories between invocations.
func Serve(ctx context.Context, options Options) error {
	options, err := checkedOptions(options)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var id [12]byte
	if _, err := rand.Read(id[:]); err != nil {
		return fmt.Errorf("name local registry container: %w", err)
	}
	name := "nodra-registry-" + hex.EncodeToString(id[:])
	start := exec.CommandContext(ctx, options.Runtime, containerArguments(options, name)...)
	start.Env, start.Stdout, start.Stderr = options.Environment, options.Log, options.Log
	start.WaitDelay = 2 * time.Second
	if err := start.Start(); err != nil {
		return fmt.Errorf("start local registry: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- start.Wait() }()
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	probed := make(chan error, 1)
	go func() { probed <- waitForRegistry(probeCtx, options, name) }()
	select {
	case err := <-done:
		if ctx.Err() != nil {
			return removeContainer(options, name)
		}
		if err == nil {
			err = errors.New("registry stopped before becoming ready")
		}
		return fmt.Errorf("start local registry: %w", err)
	case err := <-probed:
		if err != nil {
			_ = start.Process.Kill()
			<-done
			cleanupErr := removeContainer(options, name)
			if ctx.Err() != nil {
				return cleanupErr
			}
			return errors.Join(err, cleanupErr)
		}
	}
	if options.Ready != nil {
		options.Ready(options.Listen)
	}
	if err := <-done; ctx.Err() != nil {
		return removeContainer(options, name)
	} else if err != nil {
		return fmt.Errorf("local registry: %w", err)
	}
	return nil
}

func checkedOptions(options Options) (Options, error) {
	if !filepath.IsAbs(options.Runtime) {
		return Options{}, fmt.Errorf("%w: an absolute OCI runtime path is required", ErrInvalidOptions)
	}
	if options.Listen == "" {
		options.Listen = DefaultListen
	}
	address, err := Endpoint(options.Listen)
	if err != nil {
		return Options{}, err
	}
	host, port, _ := net.SplitHostPort(address)
	if host == "localhost" {
		host = "127.0.0.1"
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.IsLoopback() {
		return Options{}, fmt.Errorf("%w: the local registry listens on a loopback address", ErrInvalidOptions)
	}
	options.Listen = net.JoinHostPort(host, port)
	if options.Image == "" {
		options.Image = DefaultImage
	}
	if len(options.Image) > 512 || strings.HasPrefix(options.Image, "-") || strings.ContainsAny(options.Image, "\x00\r\n\t ") {
		return Options{}, fmt.Errorf("%w: invalid registry image", ErrInvalidOptions)
	}
	if options.Volume == "" {
		options.Volume = DefaultVolume
	}
	if !registryVolume.MatchString(options.Volume) {
		return Options{}, fmt.Errorf("%w: invalid OCI registry volume name", ErrInvalidOptions)
	}
	return options, nil
}

func containerArguments(options Options, name string) []string {
	args := []string{"run", "--rm", "--init", "--name", name, "--publish", options.Listen + ":5000",
		"--mount", "type=volume,source=" + options.Volume + ",target=/var/lib/registry"}
	if options.Offline {
		args = append(args, "--pull=never")
	}
	return append(args, options.Image)
}

func removeContainer(options Options, name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, options.Runtime, "rm", "--force", name)
	command.Env = options.Environment
	output, err := command.CombinedOutput()
	if err == nil {
		return nil
	}
	message := strings.ToLower(string(output))
	if strings.Contains(message, "no such container") || strings.Contains(message, "no container with name") {
		return nil
	}
	return fmt.Errorf("remove local registry container %s: %w", name, err)
}

func waitForRegistry(ctx context.Context, options Options, name string) error {
	transport := &http.Transport{DisableKeepAlives: true}
	client := &http.Client{
		Transport: transport, Timeout: time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+options.Listen+"/v2/", nil)
		if err != nil {
			return err
		}
		if response, err := client.Do(request); err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK && strings.EqualFold(response.Header.Get("Docker-Distribution-API-Version"), "registry/2.0") {
				command := exec.CommandContext(ctx, options.Runtime, "inspect", "--type", "container", "--format", "{{.State.Running}}", name)
				command.Env = options.Environment
				if output, err := command.Output(); err == nil && strings.TrimSpace(string(output)) == "true" {
					return nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for local registry at %s: %w", options.Listen, ctx.Err())
		case <-ticker.C:
		}
	}
}

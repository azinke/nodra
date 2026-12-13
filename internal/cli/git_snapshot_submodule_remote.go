package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type submoduleRemote struct {
	hosts   map[string]bool
	offline bool
}

func newSubmoduleRemote(hosts []string, offline bool) (submoduleRemote, error) {
	remote := submoduleRemote{hosts: make(map[string]bool, len(hosts)), offline: offline}
	for _, input := range hosts {
		host, err := url.Parse("https://" + input)
		if err != nil || host.Hostname() == "" || host.Host != input || host.Path != "" || host.User != nil || strings.ContainsAny(input, "*/\\?#% \t\r\n") {
			return submoduleRemote{}, fmt.Errorf("invalid --submodule-host %q (use a host or host:port)", input)
		}
		remote.hosts[strings.ToLower(host.Host)] = true
	}
	return remote, nil
}

func (remote submoduleRemote) endpoint(raw string) (string, error) {
	address, err := url.Parse(raw)
	if err != nil || address.Scheme != "https" || address.Hostname() == "" || address.User != nil ||
		address.RawQuery != "" || address.ForceQuery || strings.ContainsAny(raw, "#\\\x00\t\r\n") || address.Path == "" || address.Path == "/" {
		return "", errors.New("submodule requires an absolute HTTPS repository URL without credentials, query or fragment")
	}
	if !remote.hosts[strings.ToLower(address.Host)] {
		return "", fmt.Errorf("HTTPS submodule host %q is untrusted (use --submodule-host)", address.Host)
	}
	return address.String(), nil
}

func (remote submoduleRemote) fetch(ctx context.Context, frozen, name, oid, target string) error {
	if remote.offline || len(remote.hosts) == 0 {
		return fmt.Errorf("submodule %q needs commit %s in a locally initialized checkout", name, oid)
	}
	rawURL, err := frozenSubmoduleURL(ctx, frozen, name)
	if err != nil {
		return err
	}
	address, err := remote.endpoint(rawURL)
	if err != nil {
		return fmt.Errorf("submodule %q: %w", name, err)
	}
	if err := os.Mkdir(target, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	entries, err := os.ReadDir(target)
	if err != nil || len(entries) != 0 {
		return fmt.Errorf("destination for submodule %q is not empty", name)
	}
	args := []string{"init", "--quiet", "--template="}
	env := []string{"GIT_DEFAULT_HASH=sha1"}
	if len(oid) == 64 {
		args = append(args, "--object-format=sha256")
		env = nil
	}
	if _, err := snapshotGit(ctx, target, env, args...); err != nil {
		return err
	}
	if err := fetchHTTPSSubmodule(ctx, target, address, oid); err != nil {
		return fmt.Errorf("fetch pinned commit %s for submodule %q: %w", oid, name, err)
	}
	return nil
}

func frozenSubmoduleURL(ctx context.Context, frozen, name string) (string, error) {
	file := filepath.Join(frozen, ".gitmodules")
	if info, err := os.Lstat(file); err != nil || !info.Mode().IsRegular() {
		return "", errors.New("snapshot has no regular .gitmodules file")
	}
	config, err := snapshotGit(ctx, frozen, nil, "config", "--file", file, "--no-includes", "--null", "--get-regexp", `^submodule\..*\.(path|url)$`)
	if err != nil {
		return "", fmt.Errorf("read frozen .gitmodules: %w", err)
	}
	paths, urls := make(map[string]string), make(map[string]string)
	for record := range strings.SplitSeq(config, "\x00") {
		if record == "" {
			continue
		}
		key, value, found := strings.Cut(record, "\n")
		index := strings.LastIndexByte(key, '.')
		if !found || index < 0 {
			return "", errors.New("invalid frozen .gitmodules entry")
		}
		section, option := key[:index], key[index+1:]
		entries := paths
		if option == "url" {
			entries = urls
		}
		if _, exists := entries[section]; exists {
			return "", errors.New("duplicate frozen .gitmodules entry")
		}
		entries[section] = value
	}
	var target string
	for section, path := range paths {
		if path != name {
			continue
		}
		if target != "" || urls[section] == "" {
			return "", fmt.Errorf("submodule %q needs one frozen HTTPS URL", name)
		}
		target = urls[section]
	}
	if target == "" {
		return "", fmt.Errorf("submodule %q has no frozen URL", name)
	}
	return target, nil
}

func fetchHTTPSSubmodule(ctx context.Context, target, address, oid string) (resultErr error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	// libcurl can read .netrc directly, independently of Git helpers.
	credentialDir, err := os.MkdirTemp(filepath.Dir(target), "credentials-")
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, os.RemoveAll(credentialDir)) }()
	command := exec.CommandContext(ctx, "git", "-C", target,
		"-c", "credential.helper=", "-c", "core.askPass=", "-c", "http.extraHeader=", "-c", "http.proxy=",
		"-c", "http.followRedirects=false", "-c", "http.sslVerify=true",
		"-c", "http.lowSpeedLimit=1", "-c", "http.lowSpeedTime=30",
		"-c", "protocol.allow=never", "-c", "protocol.https.allow=always",
		"fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--depth=1", "--", address, oid)
	command.Env = []string{
		"HOME=" + credentialDir, "USERPROFILE=" + credentialDir, "XDG_CONFIG_HOME=" + credentialDir,
		"NETRC=" + filepath.Join(credentialDir, ".netrc"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1",
	}
	for _, key := range []string{"PATH", "SystemRoot", "WINDIR"} {
		if value, present := os.LookupEnv(key); present {
			command.Env = append(command.Env, key+"="+value)
		}
	}
	if err := command.Run(); err != nil {
		return errors.Join(ctx.Err(), err)
	}
	return nil
}

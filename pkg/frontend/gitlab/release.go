package gitlab

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/azinke/nodra/pkg/fsroot"
	"github.com/azinke/nodra/pkg/workflow"
)

const LocalPublishToken = "NOD_LOCAL_PUBLISH_TOKEN"

func localReleaseCommand(endpoint string, raw any, environment map[string]string) (string, error) {
	origin, err := url.Parse(endpoint)
	if err != nil || origin.Scheme != "http" || origin.Port() == "" || origin.User != nil ||
		origin.RawQuery != "" || origin.Fragment != "" || origin.Path != "/api/v4" {
		return "", errors.New("local publish endpoint must use a literal loopback HTTP address")
	}
	host, err := netip.ParseAddr(origin.Hostname())
	if err != nil || !host.IsLoopback() {
		return "", errors.New("local publish endpoint must use a literal loopback HTTP address")
	}
	mapping := configMap(raw)
	data := make(map[string]any, len(mapping))
	var notesFile string
	expand := func(value string) (string, error) { return expandRuntimeString(value, environment) }
	for _, key := range []string{"tag_name", "tag_message", "name", "description", "ref", "released_at"} {
		raw, set := mapping[key].(string)
		if !set {
			continue
		}
		value, err := expand(raw)
		if err != nil {
			return "", fmt.Errorf("expand release:%s: %w", key, err)
		}
		switch key {
		case "tag_name":
			if len(value) == 0 || len(value) > 255 || strings.ContainsAny(value, "\x00\r\n") {
				return "", errors.New("release:tag_name must expand to a valid tag")
			}
		case "released_at":
			if _, err := time.Parse(time.RFC3339, value); err != nil && value != workflow.AttemptStartPlaceholder {
				return "", errors.New("release:released_at must be an RFC3339 timestamp")
			}
		case "description":
			if file, relative := strings.CutPrefix(value, "./"); relative && fsroot.ValidName(file) {
				notesFile = file
			}
		}
		data[key] = value
	}
	if millis, exists := mapping["milestones"]; exists {
		values, err := stringList(millis, "release:milestones")
		if err != nil {
			return "", err
		}
		for index, text := range values {
			values[index], err = expand(text)
			if err != nil {
				return "", err
			}
		}
		data["milestones"] = values
	}
	if assets := configMap(mapping["assets"]); assets != nil {
		var links []map[string]string
		for _, rawLink := range assets["links"].([]any) {
			link := make(map[string]string)
			for key, rawValue := range configMap(rawLink) {
				value, err := expand(rawValue.(string))
				if err != nil {
					return "", err
				}
				if key == "filepath" {
					key = "direct_asset_path"
				}
				link[key] = value
			}
			links = append(links, link)
		}
		data["assets"] = map[string]any{"links": links}
	}
	if _, explicit := data["ref"]; !explicit && environment["CI_COMMIT_SHA"] != "" {
		data["ref"] = environment["CI_COMMIT_SHA"]
	}
	project := environment["CI_PROJECT_ID"]
	if project == "" {
		project = "local"
	}
	address := endpoint + "/projects/" + url.PathEscape(project) + "/releases"
	payload, err := json.Marshal(data)
	if err != nil {
		return "", err
	}
	curl := "curl --disable --noproxy '*' --max-time 30 --silent --show-error --fail --output /dev/null" +
		" --header \"JOB-TOKEN: $" + LocalPublishToken + "\""
	postJSON := curl + " --header 'Content-Type: application/json' --data-binary " + shellQuote(string(payload)) + " " + shellQuote(address)
	if notesFile == "" {
		return postJSON, nil
	}
	postFile := curl + " --data-urlencode " + shellQuote("record="+string(payload)) + " --data-urlencode 'notes_present=1'" +
		" --data-urlencode \"description@$nod_release_notes\" " + shellQuote(address)
	notes := shellQuote("./" + notesFile)
	return "if [ -f " + notes + " ]; then " +
		"nod_release_notes=$(realpath -- " + notes + ") && case \"$nod_release_notes\" in " +
		"\"$(pwd -P)\"/*) " + postFile + " ;; " +
		"*) printf '%s\\n' 'release notes must stay inside the job workspace' >&2; false ;; esac; " +
		"else " + postJSON + "; fi", nil
}

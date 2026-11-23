package gitlab

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strings"

	"github.com/azinke/nodra/pkg/publish"
)

// LocalPublishHandler serves a workspace-scoped subset of the GitLab
// releases and generic packages API. It never contacts GitLab.
func LocalPublishHandler(store *publish.Store, token string) http.Handler {
	expected := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(output http.ResponseWriter, request *http.Request) {
		supplied := request.Header.Get("JOB-TOKEN")
		if supplied == "" {
			supplied = request.Header.Get("PRIVATE-TOKEN")
		}
		if supplied == "" {
			authorization := request.Header.Get("Authorization")
			supplied, _ = strings.CutPrefix(authorization, "Bearer ")
			if user, password, ok := request.BasicAuth(); ok && user == "gitlab-ci-token" {
				supplied = password
			}
		}
		actual := sha256.Sum256([]byte(supplied))
		if token == "" || subtle.ConstantTimeCompare(actual[:], expected[:]) != 1 {
			publishResponse(output, http.StatusUnauthorized, "invalid local publication token")
			return
		}
		route, ok := strings.CutPrefix(request.URL.EscapedPath(), "/api/v4/projects/")
		if !ok {
			publishResponse(output, http.StatusNotFound, "local publication route not found")
			return
		}
		parts := strings.Split(route, "/")
		for index := range parts {
			value, err := url.PathUnescape(parts[index])
			if err != nil || value == "" || len(value) > 500 || strings.ContainsAny(value, "\x00\r\n") {
				publishResponse(output, http.StatusBadRequest, "invalid local publication path")
				return
			}
			parts[index] = value
		}
		switch {
		case len(parts) == 2 && parts[1] == "releases" && request.Method == http.MethodPost:
			createMockRelease(output, request, store, parts[0])
		case len(parts) == 3 && parts[1] == "releases" && (request.Method == http.MethodGet || request.Method == http.MethodHead):
			serveMockPublication(output, request, store, "release:"+parts[0], parts[2], "application/json")
		case len(parts) >= 6 && parts[1] == "packages" && parts[2] == "generic":
			namespace, key := "package:"+parts[0], strings.Join(parts[3:], "\x00")
			switch request.Method {
			case http.MethodPut:
				writeMockPublication(output, store.Put(namespace, key, request.Body, 1<<30))
			case http.MethodGet, http.MethodHead:
				serveMockPublication(output, request, store, namespace, key, "application/octet-stream")
			default:
				publishResponse(output, http.StatusMethodNotAllowed, "unsupported package method")
			}
		default:
			publishResponse(output, http.StatusNotFound, "local publication route not found")
		}
	})
}

func createMockRelease(output http.ResponseWriter, request *http.Request, store *publish.Store, project string) {
	const maxReleaseBytes = 2 << 20
	data, err := io.ReadAll(io.LimitReader(request.Body, maxReleaseBytes+1))
	if err != nil || len(data) > maxReleaseBytes {
		publishResponse(output, http.StatusRequestEntityTooLarge, "release body exceeds size limit")
		return
	}
	var record map[string]any
	body := data
	var notes string
	var notesSet bool
	if strings.HasPrefix(request.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		values, err := url.ParseQuery(string(data))
		if err != nil {
			publishResponse(output, http.StatusBadRequest, "invalid release form")
			return
		}
		body = []byte(values.Get("record"))
		notes = values.Get("description")
		notesSet = values.Has("description") || values.Get("notes_present") == "1"
	}
	if err := json.Unmarshal(body, &record); err != nil || record == nil {
		publishResponse(output, http.StatusBadRequest, "invalid release JSON")
		return
	}
	tag, _ := record["tag_name"].(string)
	if len(tag) == 0 || len(tag) > 255 || strings.ContainsAny(tag, "\x00\r\n") {
		publishResponse(output, http.StatusBadRequest, "release requires a valid tag_name")
		return
	}
	if name, _ := record["name"].(string); name == "" {
		record["name"] = tag
	}
	if notesSet {
		record["description"] = notes
	}
	data, err = json.Marshal(record)
	if err != nil {
		publishResponse(output, http.StatusBadRequest, "invalid release data")
		return
	}
	if err := store.Put("release:"+project, tag, bytes.NewReader(data), maxReleaseBytes); err != nil {
		writeMockPublication(output, err)
		return
	}
	output.Header().Set("Content-Type", "application/json")
	output.WriteHeader(http.StatusCreated)
	_, _ = output.Write(data)
}

func writeMockPublication(output http.ResponseWriter, err error) {
	switch {
	case err == nil:
		publishResponse(output, http.StatusCreated, "201 Created")
	case errors.Is(err, fs.ErrExist):
		publishResponse(output, http.StatusConflict, "publication already exists")
	case errors.Is(err, publish.ErrLimit):
		publishResponse(output, http.StatusRequestEntityTooLarge, "publication exceeds size limit")
	default:
		publishResponse(output, http.StatusInternalServerError, "local publication failed")
	}
}

func serveMockPublication(output http.ResponseWriter, request *http.Request, store *publish.Store, namespace, key, contentType string) {
	file, err := store.Get(namespace, key)
	if err != nil {
		publishResponse(output, http.StatusNotFound, "publication not found")
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		publishResponse(output, http.StatusInternalServerError, "local publication failed")
		return
	}
	output.Header().Set("Content-Type", contentType)
	http.ServeContent(output, request, "", info.ModTime(), file)
}

func publishResponse(output http.ResponseWriter, status int, message string) {
	output.Header().Set("Content-Type", "application/json")
	output.WriteHeader(status)
	_ = json.NewEncoder(output).Encode(map[string]string{"message": message})
}

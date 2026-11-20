package ui

import (
	"fmt"
	"strings"
	"time"
)

type PagesDeployment struct {
	ID         string     `json:"id"`
	PathPrefix string     `json:"path_prefix,omitempty"`
	Publish    string     `json:"publish"`
	RunID      string     `json:"run_id"`
	Job        string     `json:"job"`
	Attempt    int        `json:"attempt"`
	Files      int        `json:"files"`
	Bytes      int64      `json:"bytes"`
	Created    time.Time  `json:"created"`
	Expires    *time.Time `json:"expires,omitempty"`
}

type PagesList struct {
	Deployments []PagesDeployment `json:"deployments"`
}

type PagesRemoval struct {
	Removed []PagesDeployment `json:"removed"`
}

type PagesServe struct {
	URL string `json:"url"`
}

func (reporter *Reporter) writePagesList(content PagesList) error {
	if len(content.Deployments) == 0 {
		return writeFull(reporter.options.Stdout, []byte("No Pages deployments; run a Pages job with --pages\n"))
	}
	var output strings.Builder
	for _, deployment := range content.Deployments {
		prefix := "(main)"
		if deployment.PathPrefix != "" {
			prefix = "/" + deployment.PathPrefix + "/"
		}
		expires := "never"
		if deployment.Expires != nil {
			expires = deployment.Expires.Local().Format(time.RFC3339)
		}
		fmt.Fprintf(&output, "%s  %-12s  %s #%d  %d file(s), %s  created %s  expires %s\n",
			safeInline(deployment.ID[:min(12, len(deployment.ID))]), safeInline(prefix), safeInline(deployment.Job),
			deployment.Attempt, deployment.Files, byteCount(deployment.Bytes),
			deployment.Created.Local().Format(time.RFC3339), expires)
	}
	return writeFull(reporter.options.Stdout, []byte(output.String()))
}

func (reporter *Reporter) writePagesRemoval(content PagesRemoval) error {
	var output strings.Builder
	for _, deployment := range content.Removed {
		fmt.Fprintf(&output, "Removed Pages deployment %s\n", safeInline(deployment.ID))
	}
	return writeFull(reporter.options.Stdout, []byte(output.String()))
}

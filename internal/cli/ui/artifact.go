package ui

import (
	"fmt"
	"strings"
)

type ArtifactSummary struct {
	Attempt int    `json:"attempt"`
	Bytes   int64  `json:"bytes"`
	Files   int    `json:"files"`
	ID      string `json:"id"`
	Job     string `json:"job"`
	RunID   string `json:"run_id"`
}

type ArtifactList struct {
	Artifacts []ArtifactSummary `json:"artifacts"`
}

func (reporter *Reporter) writeArtifactList(content ArtifactList) error {
	if len(content.Artifacts) == 0 {
		return writeFull(reporter.options.Stdout, []byte("No retained job artifacts\n"))
	}
	var output strings.Builder
	for _, item := range content.Artifacts {
		fmt.Fprintf(&output, "%s  %s #%d  %d file(s), %s\n",
			safeInline(item.ID), safeInline(item.Job), item.Attempt, item.Files, byteCount(item.Bytes))
	}
	return writeFull(reporter.options.Stdout, []byte(output.String()))
}

type ArtifactExtraction struct {
	ID     string   `json:"id"`
	Output string   `json:"output"`
	Files  []string `json:"files"`
}

func (reporter *Reporter) writeArtifactExtraction(content ArtifactExtraction) error {
	return writeFull(reporter.options.Stdout, []byte(fmt.Sprintf(
		"Extracted %d artifact file(s) to %s\n", len(content.Files), safeInline(content.Output),
	)))
}

type CacheExtraction struct {
	Key    string   `json:"key"`
	Output string   `json:"output"`
	Files  []string `json:"files"`
}

func (reporter *Reporter) writeCacheExtraction(content CacheExtraction) error {
	return writeFull(reporter.options.Stdout, []byte(fmt.Sprintf(
		"Extracted %d cache file(s) to %s\n", len(content.Files), safeInline(content.Output),
	)))
}

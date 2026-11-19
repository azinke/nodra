package ui

import "fmt"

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

package engine

import (
	"bytes"

	"github.com/azinke/nodra/pkg/workflow"
)

const generatedRunIDMarker = "<generated-run-id>"

// NormalizeRunIDs replaces controller-generated run identities with the stable
// marker used in retry fingerprints. It scans data once regardless of the
// number of identities. Unmatched data is returned without copying; callers
// must treat the returned slice as read-only.
func NormalizeRunIDs(data []byte, ids []string) []byte {
	first, multiple := "", false
	for _, id := range ids {
		if !workflow.ValidRunID(id) {
			continue
		}
		if first == "" {
			first = id
		} else if first != id {
			multiple = true
		}
	}
	if first == "" {
		return data
	}
	// Most root runs have only one identity. Keep their SIMD-assisted byte
	// search rather than paying a scalar matcher cost for ordinary scripts.
	if !multiple {
		return normalizeSingleRunID(data, first)
	}
	// The rolling hash only locates candidates; exact identity comparison below
	// prevents collisions from changing the normalized output.
	const base uint64 = 131
	power := uint64(1)
	for range 32 {
		power *= base
	}
	known := make(map[uint64][]string, len(ids))
	for _, id := range ids {
		if !workflow.ValidRunID(id) {
			continue
		}
		var hash uint64
		for index := range len(id) {
			hash = hash*base + uint64(id[index])
		}
		known[hash] = append(known[hash], id)
	}
	if len(known) == 0 {
		return data
	}
	var normalized []byte
	var hash uint64
	start, hexadecimal := 0, 0
	lastID := ""
	for index, value := range data {
		if !(value >= '0' && value <= '9' || value >= 'a' && value <= 'f') {
			hexadecimal, hash = 0, 0
			continue
		}
		hexadecimal++
		hash = hash*base + uint64(value)
		if hexadecimal > 32 {
			hash -= uint64(data[index-32]) * power
		}
		if hexadecimal < 32 {
			continue
		}
		matched := ""
		for _, id := range known[hash] {
			if string(data[index-31:index+1]) == id {
				matched = id
				break
			}
		}
		if matched == "" {
			continue
		}
		if index-31 < start {
			if matched != lastID {
				// Overlapping different identities were historically resolved
				// in controller order. Preserve that encoding on this rare
				// input without burdening ordinary nonoverlapping identities.
				return normalizeOverlappingIDs(data, ids)
			}
			continue
		}
		if normalized == nil {
			normalized = make([]byte, 0, len(data))
		}
		normalized = append(normalized, data[start:index-31]...)
		normalized = append(normalized, generatedRunIDMarker...)
		start, lastID = index+1, matched
	}
	if normalized == nil {
		return data
	}
	return append(normalized, data[start:]...)
}

func normalizeSingleRunID(data []byte, id string) []byte {
	needle := []byte(id)
	index := bytes.Index(data, needle)
	if index < 0 {
		return data
	}
	normalized := make([]byte, 0, len(data))
	start := 0
	for index >= 0 {
		normalized = append(normalized, data[start:start+index]...)
		normalized = append(normalized, generatedRunIDMarker...)
		start += index + len(id)
		index = bytes.Index(data[start:], needle)
	}
	return append(normalized, data[start:]...)
}

func normalizeOverlappingIDs(data []byte, ids []string) []byte {
	for _, id := range ids {
		if workflow.ValidRunID(id) {
			data = bytes.ReplaceAll(data, []byte(id), []byte(generatedRunIDMarker))
		}
	}
	return data
}

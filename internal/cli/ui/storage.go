package ui

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

type StorageKindStats struct {
	Kind               string     `json:"kind"`
	Records            int        `json:"records"`
	ExpiredRecords     int        `json:"expired_records"`
	MissingBlobRecords int        `json:"missing_blob_records"`
	OldestCreated      *time.Time `json:"oldest_created,omitempty"`
	NewestCreated      *time.Time `json:"newest_created,omitempty"`
	NextExpiry         *time.Time `json:"next_expiry,omitempty"`
	LogicalBlobBytes   int64      `json:"logical_blob_bytes"`
	UniqueBlobBytes    int64      `json:"unique_blob_bytes"`
	RecordBytes        int64      `json:"record_bytes"`
}

type StorageStats struct {
	GeneratedAt        time.Time          `json:"generated_at"`
	Kinds              []StorageKindStats `json:"kinds"`
	UniqueBlobBytes    int64              `json:"unique_blob_bytes"`
	OrphanBlobs        int                `json:"orphan_blobs"`
	OrphanBlobBytes    int64              `json:"orphan_blob_bytes"`
	MissingBlobRecords int                `json:"missing_blob_records"`
	RecordBytes        int64              `json:"record_bytes"`
	TemporaryFiles     int                `json:"temporary_files"`
	TemporaryBytes     int64              `json:"temporary_bytes"`
	TotalBytes         int64              `json:"total_bytes"`
}

type StoragePrune struct {
	DryRun                    bool           `json:"dry_run"`
	Canceled                  bool           `json:"canceled,omitempty"`
	ExpiredRecords            int            `json:"expired_records"`
	OlderRecords              int            `json:"older_records"`
	RecordsByKind             map[string]int `json:"records_by_kind"`
	EstimatedReclaimableBytes int64          `json:"estimated_reclaimable_bytes"`
	TemporaryFiles            int            `json:"temporary_files"`
	TemporaryBytes            int64          `json:"temporary_bytes"`
	ReclaimedBlobBytes        int64          `json:"reclaimed_blob_bytes"`
	ReclaimedBlobs            int            `json:"reclaimed_blobs"`
	RemovedTemporaryFiles     int            `json:"removed_temporary_files"`
	// SupersededRecords counts Pages deployments replaced by newer ones.
	SupersededRecords int `json:"superseded_records,omitempty"`
}

func (reporter *Reporter) writeStorageStats(content StorageStats) error {
	var output strings.Builder
	fmt.Fprintf(&output, "Storage stats as of %s\n", content.GeneratedAt.Format(time.RFC3339))
	for _, kind := range content.Kinds {
		fmt.Fprintf(&output, "%s: %d record(s), %s logical blobs, %s unique blobs, %s record files",
			safeInline(kind.Kind), kind.Records, byteCount(kind.LogicalBlobBytes),
			byteCount(kind.UniqueBlobBytes), byteCount(kind.RecordBytes))
		if kind.ExpiredRecords > 0 {
			fmt.Fprintf(&output, ", %d expired", kind.ExpiredRecords)
		}
		if kind.MissingBlobRecords > 0 {
			fmt.Fprintf(&output, ", %d missing blob(s)", kind.MissingBlobRecords)
		}
		if kind.OldestCreated != nil {
			fmt.Fprintf(&output, ", created %s to %s",
				kind.OldestCreated.Format(time.RFC3339), kind.NewestCreated.Format(time.RFC3339))
		}
		if kind.NextExpiry != nil {
			fmt.Fprintf(&output, ", next expiry %s", kind.NextExpiry.Format(time.RFC3339))
		}
		output.WriteByte('\n')
	}
	fmt.Fprintf(&output, "Unique blobs: %s\nOrphan blobs: %d (%s)\nMissing blob records: %d\nRecord files: %s\nTemporary files: %d (%s)\nTotal stored: %s\n",
		byteCount(content.UniqueBlobBytes), content.OrphanBlobs, byteCount(content.OrphanBlobBytes),
		content.MissingBlobRecords, byteCount(content.RecordBytes), content.TemporaryFiles,
		byteCount(content.TemporaryBytes), byteCount(content.TotalBytes))
	return writeFull(reporter.options.Stdout, []byte(output.String()))
}

func (reporter *Reporter) writeStoragePrune(content StoragePrune) error {
	var output strings.Builder
	if content.Canceled {
		output.WriteString("Prune canceled\n")
	} else if content.DryRun {
		fmt.Fprintf(&output, "Would remove %d expired and %d older record(s), plus %d abandoned temporary file(s) (%s); estimated reclaimable blobs: %s\n",
			content.ExpiredRecords, content.OlderRecords, content.TemporaryFiles,
			byteCount(content.TemporaryBytes), byteCount(content.EstimatedReclaimableBytes))
	} else {
		fmt.Fprintf(&output, "Removed %d expired and %d older record(s); reclaimed %s in %d blob(s); removed %d temporary file(s)\n",
			content.ExpiredRecords, content.OlderRecords, byteCount(content.ReclaimedBlobBytes),
			content.ReclaimedBlobs, content.RemovedTemporaryFiles)
	}
	if content.SupersededRecords > 0 {
		verb := "Removed"
		if content.DryRun {
			verb = "Would remove"
		}
		fmt.Fprintf(&output, "%s %d superseded Pages deployment(s)\n", verb, content.SupersededRecords)
	}
	kinds := make([]string, 0, len(content.RecordsByKind))
	for kind, count := range content.RecordsByKind {
		if count > 0 {
			kinds = append(kinds, kind)
		}
	}
	sort.Strings(kinds)
	for _, kind := range kinds {
		fmt.Fprintf(&output, "  %s: %d record(s)\n", safeInline(kind), content.RecordsByKind[kind])
	}
	return writeFull(reporter.options.Stdout, []byte(output.String()))
}

func byteCount(value int64) string {
	const unit = int64(1024)
	if value < unit {
		return fmt.Sprintf("%d B", value)
	}
	div, exp := unit, 0
	for n := value / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(value)/float64(div), "KMGTPE"[exp])
}

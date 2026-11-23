package gitlab

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/azinke/nodra/pkg/artifact"
)

func (provider *ProjectArtifacts) supportsDotenvReports(ctx context.Context) (bool, error) {
	const unavailable, available = 1, 2
	if support := provider.dotenvSupport.Load(); support != 0 {
		return support == available, nil
	}
	address := strings.TrimSuffix(provider.resolver.endpoint.String(), "/") + "/api/v4/version"
	response, err := provider.get(ctx, address, false)
	if err != nil {
		return false, fmt.Errorf("check GitLab dotenv report download support: %w", err)
	}
	defer response.Body.Close()
	const limit = 64 << 10
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	var metadata struct {
		Version string `json:"version"`
	}
	if err != nil || len(body) > limit || json.Unmarshal(body, &metadata) != nil {
		return false, errors.New("invalid or oversized GitLab version response")
	}
	parts := strings.SplitN(metadata.Version, ".", 3)
	if len(parts) < 2 {
		return false, errors.New("GitLab version response has no recognizable version")
	}
	major, majorErr := strconv.Atoi(parts[0])
	minor, minorErr := strconv.Atoi(parts[1])
	if majorErr != nil || minorErr != nil || major < 1 || minor < 0 {
		return false, errors.New("GitLab version response has no recognizable version")
	}
	var support uint32 = unavailable
	if major > 19 || major == 19 && minor >= 4 {
		support = available
	}
	provider.dotenvSupport.CompareAndSwap(0, support)
	return provider.dotenvSupport.Load() == available, nil
}

func (provider *ProjectArtifacts) getDotenvReport(ctx context.Context, address string) (map[string]string, error) {
	response, err := provider.get(ctx, address+"?file_type=dotenv", true)
	if err != nil {
		return nil, fmt.Errorf("download GitLab dotenv report: %w", err)
	}
	defer response.Body.Close()
	report := bufio.NewReader(response.Body)
	header, err := report.Peek(4)
	if err != nil && !errors.Is(err, io.EOF) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("could not read GitLab dotenv report")
	}
	switch string(header) {
	case "PK\x03\x04", "PK\x05\x06", "PK\x07\x08":
		return nil, errors.New("GitLab returned a ZIP archive instead of a dotenv report")
	}
	var contents io.Reader = report
	if len(header) >= 2 && header[0] == 0x1f && header[1] == 0x8b {
		gzipReport, err := gzip.NewReader(io.LimitReader(report, 2*artifact.MaxDotenvBytes))
		if err != nil {
			return nil, errors.New("invalid compressed GitLab dotenv report")
		}
		defer gzipReport.Close()
		contents = gzipReport
	}
	variables, err := artifact.ParseDotenv(contents)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return variables, err
}

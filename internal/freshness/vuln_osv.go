package freshness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
)

// osvRequest is the POST body for the OSV.dev query endpoint.
type osvRequest struct {
	Package osvPackage `json:"package"`
	Version string     `json:"version"`
}

// osvPackage identifies a package in the OSV API.
type osvPackage struct {
	Name      string `json:"name"`
	Ecosystem string `json:"ecosystem"`
}

// osvResponse is the response from the OSV.dev query endpoint.
type osvResponse struct {
	Vulns []osvVuln `json:"vulns"`
}

// osvVuln represents a single vulnerability from OSV.
type osvVuln struct {
	ID               string         `json:"id"`
	Summary          string         `json:"summary"`
	Severity         []osvSeverity  `json:"severity"`
	DatabaseSpecific *osvDBSpecific `json:"database_specific"`
	Affected         []osvAffected  `json:"affected"`
}

// osvAffected is one affected-package entry of an OSV vulnerability.
type osvAffected struct {
	Package  osvPackage `json:"package"`
	Versions []string   `json:"versions"`
	Ranges   []struct {
		Events []struct {
			Fixed        string `json:"fixed"`
			LastAffected string `json:"last_affected"`
		} `json:"events"`
	} `json:"ranges"`
	DatabaseSpecific struct {
		// any: a non-string value must not fail the whole response.
		LastKnownRange any `json:"last_known_affected_version_range"`
	} `json:"database_specific"`
}

// osvSeverity holds a severity score from OSV.
type osvSeverity struct {
	Type  string `json:"type"`
	Score string `json:"score"`
}

// osvDBSpecific holds database-specific metadata from OSV.
type osvDBSpecific struct {
	Severity string `json:"severity"`
}

// queryOSV sends a vulnerability query to OSV.dev and returns matching vulns.
func queryOSV(
	ctx context.Context,
	client *http.Client,
	url, name, version, ecosystem string,
) ([]VulnDep, error) {
	pkg := osvPackage{Name: name, Ecosystem: ecosystem}
	body, err := json.Marshal(osvRequest{
		Package: pkg,
		Version: version,
	})
	if err != nil {
		return nil, fmt.Errorf("marshaling osv request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("creating osv request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("querying osv: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("osv returned %d", resp.StatusCode)
	}

	var osvResp osvResponse
	if err := json.NewDecoder(resp.Body).Decode(&osvResp); err != nil {
		return nil, fmt.Errorf("decoding osv response: %w", err)
	}

	vulns := make([]VulnDep, 0, len(osvResp.Vulns))
	for _, v := range osvResp.Vulns {
		if aboveLastKnownAffected(v.Affected, pkg, version) {
			continue
		}
		vulns = append(vulns, VulnDep{
			Name:     name,
			Version:  version,
			ID:       v.ID,
			Severity: extractSeverity(v),
			Summary:  v.Summary,
		})
	}
	return vulns, nil
}

// aboveLastKnownAffected reports whether version is provably outside every
// affected entry for pkg. An advisory with no patched version is exported with
// an open-ended range (so OSV matches all later versions) and keeps the real
// upper bound in database_specific.last_known_affected_version_range.
// Anything unknown or unparsable counts as affected.
func aboveLastKnownAffected(affected []osvAffected, pkg osvPackage, version string) bool {
	matched := false
	for _, a := range affected {
		if a.Package != pkg {
			continue
		}
		matched = true
		if slices.Contains(a.Versions, version) {
			return false
		}
		for _, r := range a.Ranges {
			for _, e := range r.Events {
				if e.Fixed != "" || e.LastAffected != "" {
					return false
				}
			}
		}
		bound, _ := a.DatabaseSpecific.LastKnownRange.(string)
		if !aboveBound(version, bound) {
			return false
		}
	}
	return matched
}

// aboveBound reports whether version is above a "< X" or "<= X" bound.
// Pre-releases, build suffixes and more than three segments are not compared.
func aboveBound(version, bound string) bool {
	limit, inclusive := strings.CutPrefix(strings.TrimSpace(bound), "<=")
	if !inclusive {
		var ok bool
		if limit, ok = strings.CutPrefix(limit, "<"); !ok {
			return false
		}
	}
	v, l := parseSemver(version), parseSemver(limit)
	// parseSemver drops segments past the third, which could hide an affected version.
	if v == nil || l == nil || strings.Count(version, ".") >= semverParts || strings.Count(limit, ".") >= semverParts {
		return false
	}
	c := slices.Compare(v, l)
	return c > 0 || (c == 0 && !inclusive)
}

// extractSeverity determines severity from an OSV vuln entry.
// Priority: database_specific.severity > CVSS_V3 vector > "MEDIUM" default.
func extractSeverity(v osvVuln) string {
	if v.DatabaseSpecific != nil && v.DatabaseSpecific.Severity != "" {
		return v.DatabaseSpecific.Severity
	}
	for _, s := range v.Severity {
		if s.Type == "CVSS_V3" && s.Score != "" {
			return extractSeverityFromCVSS(s.Score)
		}
	}
	return sevMedium
}

// CVSS high-impact thresholds for severity classification.
const (
	cvssThresholdCritical = 4
	cvssThresholdHigh     = 2
)

// extractSeverityFromCVSS infers severity from a CVSS v3 vector string.
// Counts occurrences of ":H/" and ":H" at end to estimate severity.
func extractSeverityFromCVSS(vector string) string {
	count := strings.Count(vector, ":H/")
	if strings.HasSuffix(vector, ":H") {
		count++
	}

	switch {
	case count >= cvssThresholdCritical:
		return sevCritical
	case count >= cvssThresholdHigh:
		return sevHigh
	case count >= 1:
		return sevMedium
	default:
		return sevLow
	}
}

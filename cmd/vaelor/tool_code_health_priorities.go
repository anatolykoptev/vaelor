package main

import (
	"cmp"
	"context"
	"encoding/xml"
	"fmt"
	"go/ast"
	"path"
	"slices"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// prioritiesFocus ranks the families of familiesFocus by what merging them
	// could save; "priorities:<path>" limits it to one directory or file.
	prioritiesFocus = "priorities"

	// priorityWrapperLines is what each merged function is assumed to keep: its
	// signature, the call to the shared helper and one line of adaptation.
	priorityWrapperLines = 3

	// priorityClosePercent is the similarity below which a link is weak evidence
	// that two functions can share one implementation.
	priorityClosePercent = 80

	// Each risk reason takes this share of the savings off the rank.
	priorityFullPercent = 100
	priorityRiskPercent = 20

	// priorityHighReasons is the number of reasons that make a high risk.
	priorityHighReasons = 3

	priorityLow    = "low"
	priorityMedium = "medium"
	priorityHigh   = "high"

	priorityNoRisk = "one directory, unexported, close direct links"

	// Start with a shortlist. Subsequent pages use the full byte budget.
	priorityPreview = 10
)

var prioritiesMatchNote = fmt.Sprintf(
	"Go estimates. For each direct match count shorter code lines × similarity. Deduct %d lines per wrapper including the lead, floor at zero. "+
		"Structural risk only. Check behavior and side effects. Rank by savings discounted %d%% per risk factor and scaled by direct coverage. "+
		"Use focus=families with the same scope and offset=detail.",
	priorityWrapperLines, priorityRiskPercent)

type xmlPriorityResponse struct {
	XMLName xml.Name          `xml:"response"`
	Report  xmlPriorityReport `xml:"priorities"`
}

// xmlPriorityReport is one page. Offset and NextOffset count families.
type xmlPriorityReport struct {
	Offset          int           `xml:"offset,attr,omitempty"`
	NextOffset      int           `xml:"next_offset,attr,omitempty"`
	Repo            string        `xml:"repo,attr"`
	Partial         bool          `xml:"partial,attr,omitempty"`
	Files           int           `xml:"files,attr"`
	TotalFamilies   int           `xml:"total_families,attr"`
	SuppressedPairs int           `xml:"suppressed_pairs,attr,omitempty"`
	Match           string        `xml:"match"`
	Families        []xmlPriority `xml:"family"`
}

// xmlPriority summarizes one family by the function that represents it.
type xmlPriority struct {
	XMLName xml.Name `xml:"family"`
	ID      int      `xml:"id,attr"`     // as in focus=families
	Detail  int      `xml:"detail,attr"` // offset of the family in focus=families
	Size    int      `xml:"size,attr"`
	Saves   int      `xml:"saves,attr"`
	Risk    string   `xml:"risk,attr"`
	Name    string   `xml:"name,attr"`
	File    string   `xml:"file,attr"`
	Line    int      `xml:"line,attr"`
	Reasons string   `xml:",chardata"`

	score float64 // savings after the risk penalty
}

// similarPrioritiesResult ranks the families of focus=families, one row each.
func similarPrioritiesResult(ctx context.Context, root, scope string, input CodeHealthInput) *mcp.CallToolResult {
	scan, funcs, families, err := loadFamilies(ctx, root, scope, prioritiesFocus, input)
	if err != nil {
		return errResult(err.Error())
	}
	report := xmlPriorityReport{
		Offset:          scan.Offset,
		Repo:            scan.Repo,
		Partial:         scan.Partial,
		Files:           scan.Files,
		TotalFamilies:   len(families),
		SuppressedPairs: scan.SuppressedPairs,
		Match:           prioritiesMatchNote,
	}
	if scan.SuppressedPairs > 0 {
		report.Match += familiesSuppressedNote
	}
	if report, err = pagePriorities(report, rankFamilies(funcs, families)); err != nil {
		return errResult(fmt.Sprintf("marshal: %s", err))
	}
	return dupXMLResult(xmlPriorityResponse{Report: report})
}

// rankFamilies summarizes every family, best candidate for merging first.
func rankFamilies(funcs []similarFunc, families [][]similarPair) []xmlPriority {
	ranked := make([]xmlPriority, len(families))
	detail := 0
	for i, pairs := range families {
		members := familyMembers(pairs)
		ranked[i] = summarizeFamily(funcs, pairs, members)
		ranked[i].ID, ranked[i].Detail = i+1, detail
		detail += familyRowCount(funcs, pairs, members)
	}
	slices.SortFunc(ranked, func(a, b xmlPriority) int {
		return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(b.Saves, a.Saves), cmp.Compare(a.ID, b.ID))
	})
	return ranked
}

// familyRowCount avoids formatting every link in an index-only request.
// Only oversized labels or many neighbors can require continuation rows.
func familyRowCount(funcs []similarFunc, pairs []similarPair, members []int) int {
	for _, member := range members {
		d := funcs[member].decl
		if len(members)-1 > familyRowEdges || len(d.Name) > familyFieldBytes || len(d.File) > familyFieldBytes {
			return len(familyRows(0, funcs, pairs))
		}
	}
	return len(members)
}

func summarizeFamily(funcs []similarFunc, pairs []similarPair, members []int) xmlPriority {
	saves, links := familySavings(funcs, pairs, members[0])
	reasons := familyRisks(funcs, pairs, members, links)
	// A sparse chain is a weaker candidate for one helper than a star.
	coverage := float64(links) / float64(len(members)-1)
	decl := funcs[members[0]].decl
	row := xmlPriority{
		Size:    len(members),
		Saves:   saves,
		Risk:    priorityMedium,
		Name:    priorityLabel(decl.Name),
		File:    priorityLabel(decl.File),
		Line:    decl.Line,
		Reasons: strings.Join(reasons, "; "),
		score:   float64(saves) * float64(priorityFullPercent-priorityRiskPercent*len(reasons)) * coverage,
	}
	switch {
	case len(reasons) == 0:
		row.Risk, row.Reasons = priorityLow, priorityNoRisk
	case len(reasons) >= priorityHighReasons || links < len(members)-1-links:
		row.Risk = priorityHigh
	}
	return row
}

// familySavings estimates the code lines saved by merging lead with the
// functions linked directly to it, and counts those links. Each neighbor has
// one pair with lead, so it counts once; pairs between neighbors do not count.
func familySavings(funcs []similarFunc, pairs []similarPair, lead int) (saves, links int) {
	lines := countCodeLines(funcs[lead].body)
	for _, p := range pairs {
		if p.a != lead && p.b != lead {
			continue
		}
		links++
		neighbor := p.a + p.b - lead
		common := min(lines, countCodeLines(funcs[neighbor].body)) * p.percent / similarIdentical
		saves += max(0, common-priorityWrapperLines)
	}
	return max(0, saves-priorityWrapperLines), links
}

// familyRisks names what makes merging the whole family harder than its size
// suggests. links is the number of members linked directly to the first one.
func familyRisks(funcs []similarFunc, pairs []similarPair, members []int, links int) []string {
	dirs := make(map[string]bool)
	exported := 0
	for _, fn := range members {
		decl := funcs[fn].decl
		dirs[path.Dir(decl.File)] = true
		if ast.IsExported(decl.Name) {
			exported++
		}
	}
	weakest := similarIdentical
	for _, p := range pairs {
		weakest = min(weakest, p.percent)
	}

	var reasons []string
	if len(dirs) > 1 {
		reasons = append(reasons, fmt.Sprintf("spans %d directories", len(dirs)))
	}
	if exported > 0 {
		reasons = append(reasons, fmt.Sprintf("%d exported", exported))
	}
	if weakest < priorityClosePercent {
		reasons = append(reasons, fmt.Sprintf("weakest link %d%%", weakest))
	}
	if unlinked := len(members) - 1 - links; unlinked > 0 {
		reasons = append(reasons, fmt.Sprintf("%d without a direct link", unlinked))
	}
	return reasons
}

// priorityLabel shortens an unusually long label so that any row fits a page.
// The families report has the full text.
func priorityLabel(s string) string {
	part, rest := familyField(s)
	if rest != "" {
		part += "…"
	}
	return part
}

// pagePriorities adds rows from report.Offset on while they fit the response
// budget. The first page shows the highest priorities only.
func pagePriorities(report xmlPriorityReport, rows []xmlPriority) (xmlPriorityReport, error) {
	report.Offset = min(report.Offset, len(rows))
	rows = rows[report.Offset:]
	size, fit := 0, 0
	for _, row := range rows {
		data, err := xml.Marshal(row)
		if err != nil {
			return report, err
		}
		size += len(data)
		if size > mcpmeta.DefaultBudget-exactDupReserve {
			break
		}
		fit++
		if report.Offset == 0 && fit == priorityPreview {
			break
		}
	}
	if fit < len(rows) {
		if fit == 0 {
			return report, fmt.Errorf("family %d exceeds the row budget", rows[0].ID)
		}
		report.NextOffset = report.Offset + fit
	}
	report.Families = rows[:fit]
	return report, nil
}

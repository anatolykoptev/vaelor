package main

import (
	"cmp"
	"context"
	"encoding/xml"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// familiesFocus selects the pairs of similarFocus grouped into families;
	// "families:<path>" limits it to one directory or file.
	familiesFocus = "families"

	// familyRowEdges bounds the pairs in one row, so that a function with many
	// relatives continues on the next page instead of outgrowing it.
	familyRowEdges = 64

	// Two escaped attributes (up to six bytes per input byte) and one edge
	// chunk must fit together within the page budget, even for Unicode names.
	familyFieldBytes = 384

	// A shorter initial scan is useful when the report spans multiple pages.
	// Keep a one-page report intact even if it exceeds this soft limit.
	familyPreviewBytes = 4096

	familiesMatchNote = "Go. Most linked first. Links give earlier id:pct within a family. A-B and B-C do not imply A-C. Append repeated IDs across pages."

	familiesSuppressedNote = " See similar_all for suppressed templates."
)

type xmlFamilyResponse struct {
	XMLName xml.Name        `xml:"response"`
	Report  xmlFamilyReport `xml:"families"`
}

// xmlFamilyReport is one page. Offset and NextOffset count rows, not families.
type xmlFamilyReport struct {
	Offset          int         `xml:"offset,attr,omitempty"`
	NextOffset      int         `xml:"next_offset,attr,omitempty"`
	Repo            string      `xml:"repo,attr"`
	Partial         bool        `xml:"partial,attr,omitempty"`
	Files           int         `xml:"files,attr"`
	TotalFamilies   int         `xml:"total_families,attr"`
	Functions       int         `xml:"functions,attr"`
	Pairs           int         `xml:"pairs,attr"`
	SuppressedPairs int         `xml:"suppressed_pairs,attr,omitempty"` // not in Pairs
	Match           string      `xml:"match"`
	Families        []xmlFamily `xml:"family"`
}

type xmlFamily struct {
	XMLName xml.Name          `xml:"family"`
	ID      int               `xml:"id,attr"`   // rank, from 1
	Size    int               `xml:"size,attr"` // functions on all pages
	Members []xmlFamilyMember `xml:"f"`
}

// xmlFamilyMember is one row. Append name and file fragments, and concatenate
// edge lists, for consecutive rows of the same ID. Only the first has a line.
type xmlFamilyMember struct {
	XMLName xml.Name `xml:"f"`
	ID      int      `xml:"id,attr"` // position in the family, from 1
	Name    string   `xml:"name,attr,omitempty"`
	File    string   `xml:"file,attr,omitempty"`
	Line    int      `xml:"line,attr,omitempty"`
	Similar string   `xml:",chardata"` // "id:percent ...", smaller ids only
}

// similarFamiliesResult reports the pairs of focus=similar grouped into
// families, which names each function once instead of once per pair.
func similarFamiliesResult(ctx context.Context, root, scope string, input CodeHealthInput) *mcp.CallToolResult {
	scan, funcs, families, err := loadFamilies(ctx, root, scope, familiesFocus, input)
	if err != nil {
		return errResult(err.Error())
	}
	report := xmlFamilyReport{
		Offset:          scan.Offset,
		Repo:            scan.Repo,
		Partial:         scan.Partial,
		Files:           scan.Files,
		TotalFamilies:   len(families),
		SuppressedPairs: scan.SuppressedPairs,
		Match:           familiesMatchNote,
	}
	if scan.SuppressedPairs > 0 {
		report.Match += familiesSuppressedNote
	}
	var rows []xmlFamily
	for i, family := range families {
		members := familyRows(i+1, funcs, family)
		report.Pairs += len(family)
		report.Functions += members[0].Size
		rows = append(rows, members...)
	}
	if report, err = pageFamilies(report, rows); err != nil {
		return errResult(fmt.Sprintf("marshal: %s", err))
	}
	return dupXMLResult(xmlFamilyResponse{Report: report})
}

// loadFamilies scans the files in scope and returns their similar functions
// grouped into families. mode names the focus in errors.
func loadFamilies(
	ctx context.Context, root, scope, mode string, input CodeHealthInput,
) (scan xmlExactDupReport, funcs []similarFunc, families [][]similarPair, err error) {
	scan, files, err := loadSimilarFiles(ctx, root, scope, mode, input)
	if err != nil {
		return scan, nil, nil, err
	}
	funcs, pairs, suppressed, err := rankSimilarPairs(ctx, files, false)
	if err != nil {
		return scan, nil, nil, fmt.Errorf("compare functions: %w", err)
	}
	scan.SuppressedPairs = suppressed
	return scan, funcs, pairFamilies(len(funcs), pairs), nil
}

// pairFamilies splits ranked pairs of functions 0..size-1 into connected
// components, ordered by their best pair. Pairs keep their order.
func pairFamilies(size int, pairs []similarPair) [][]similarPair {
	parent := make([]int, size)
	for i := range parent {
		parent[i] = i
	}
	find := func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	for _, p := range pairs {
		parent[find(p.a)] = find(p.b)
	}

	ranks := make(interner[int])
	var families [][]similarPair
	for _, p := range pairs {
		rank := ranks.id(find(p.a))
		if rank == len(families) {
			families = append(families, nil)
		}
		families[rank] = append(families[rank], p)
	}
	return families
}

// familyMembers returns the functions of one family, the one with the most
// pairs first and ties in file order. The first represents the family.
func familyMembers(pairs []similarPair) []int {
	degree := make(map[int]int)
	for _, p := range pairs {
		degree[p.a]++
		degree[p.b]++
	}
	return slices.SortedFunc(maps.Keys(degree), func(a, b int) int {
		return cmp.Or(cmp.Compare(degree[b], degree[a]), cmp.Compare(a, b))
	})
}

// familyRows renders one family as rows of a single member each, in the order
// of familyMembers.
func familyRows(id int, funcs []similarFunc, pairs []similarPair) []xmlFamily {
	members := familyMembers(pairs)
	position := make(map[int]int, len(members))
	for i, fn := range members {
		position[fn] = i
	}
	edges := make([][]string, len(members))
	for _, p := range pairs {
		a, b := position[p.a], position[p.b]
		later := max(a, b)
		edges[later] = append(edges[later], fmt.Sprintf("%d:%d", min(a, b)+1, p.percent))
	}

	var rows []xmlFamily
	for i, fn := range members {
		decl := funcs[fn].decl
		row := xmlFamilyMember{ID: i + 1, Line: decl.Line}
		for {
			row.Name, decl.Name = familyField(decl.Name)
			row.File, decl.File = familyField(decl.File)
			n := min(len(edges[i]), familyRowEdges)
			row.Similar = strings.Join(edges[i][:n], " ")
			rows = append(rows, xmlFamily{ID: id, Size: len(members), Members: []xmlFamilyMember{row}})
			edges[i] = edges[i][n:]
			if len(edges[i]) == 0 && decl.Name == "" && decl.File == "" {
				break
			}
			row = xmlFamilyMember{ID: row.ID}
		}
	}
	return rows
}

// familyField splits unusually long labels without splitting a UTF-8 sequence.
func familyField(s string) (part, rest string) {
	if len(s) <= familyFieldBytes {
		return s, ""
	}
	n := familyFieldBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	if n == 0 {
		n = familyFieldBytes // Make progress even on malformed input.
	}
	return s[:n], s[n:]
}

// pageFamilies adds rows from report.Offset on while they fit the response
// budget, joining consecutive rows of one family.
func pageFamilies(report xmlFamilyReport, rows []xmlFamily) (xmlFamilyReport, error) {
	const capacity = mcpmeta.DefaultBudget - exactDupReserve
	remaining := capacity
	var previewRows, previewFamilies int
	report.Offset = min(report.Offset, len(rows))
	next := report.Offset
	for _, row := range rows[report.Offset:] {
		last := len(report.Families) - 1
		joins := last >= 0 && report.Families[last].ID == row.ID
		var added any = row
		if joins {
			added = row.Members
		}
		data, err := xml.Marshal(added)
		if err != nil {
			return report, err
		}
		if len(data) > remaining {
			if last < 0 {
				return report, fmt.Errorf("family %d exceeds the row budget", row.ID)
			}
			break
		}
		if !joins && next > 0 && capacity-remaining <= familyPreviewBytes {
			previewRows, previewFamilies = next, len(report.Families)
		}
		remaining -= len(data)
		next++
		if joins {
			report.Families[last].Members = append(report.Families[last].Members, row.Members...)
		} else {
			report.Families = append(report.Families, row)
		}
	}
	if next == len(rows) {
		return report, nil
	}
	// Finish the preview on a family boundary. A very large first family
	// can still span pages, so always allow progress at full capacity.
	if report.Offset == 0 && previewRows > 0 {
		report.Families = report.Families[:previewFamilies]
		next = previewRows
	}
	report.NextOffset = next
	return report, nil
}

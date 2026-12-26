package main

import (
	"context"
	"encoding/xml"
	"fmt"

	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const dataflowPython = "python"

type xmlVariables struct {
	Available  int                       `xml:"available,attr"`
	Restricted bool                      `xml:"restricted,attr,omitempty"`
	Truncated  bool                      `xml:"truncated,attr,omitempty"`
	Next       int                       `xml:"nextOffset,attr,omitempty"`
	Note       string                    `xml:"note,attr"`
	Items      []oxcodes.PackageVariable `xml:"variable"`
}

func packageVariableResult(ctx context.Context, client *oxcodes.Client, root string, input DataflowInput, resp xmlDataflowResponse, offset, limit int) (*mcp.CallToolResult, error) {
	if input.Language != "go" && input.Language != dataflowPython {
		return errResult("focus=variables supports go and python"), nil
	}
	// Keep the backend window stable across pages. A small presentation limit
	// would otherwise stop the scan before reaching the importing file.
	result, err := client.DataflowAnalyze(ctx, oxcodes.DataflowInput{Root: root, Language: input.Language, MaxResults: 256, FileGlob: input.FileGlob, ExcludeGlob: input.ExcludeGlob})
	if err != nil {
		return errResult(fmt.Sprintf("variable analysis: %v", err)), nil
	}
	if result.PackageVariables == nil {
		return errResult("ox-codes returned no variable analysis for this language. Check the backend version."), nil
	}
	items := result.PackageVariables
	page := &xmlVariables{Available: len(items), Restricted: input.FileGlob != "" || input.ExcludeGlob != "", Truncated: result.PackageVariablesTruncated || result.FilesTruncated, Note: "Read locations are examples. Missing reads do not establish unused code."}
	if input.Language == dataflowPython {
		page.Note = "Resolved module imports with observed reads only. Dynamic imports and local reads are outside this view."
	}
	resp.Dataflow.Variables = page
	resp.Dataflow.DurationMS = result.DurationMS
	resp.Dataflow.FilesAnalyzed = result.FilesAnalyzed
	offset = min(offset, len(items))
	page.Items = items[offset : offset+min(limit, len(items)-offset)]
	budget := xmlBodyBudget(ctx, budgetOverride(input.MaxBytes))
	for {
		end := offset + len(page.Items)
		if end < len(items) {
			page.Next = end
		}
		data, err := xml.Marshal(resp)
		if err != nil {
			return nil, err
		}
		if len(xml.Header)+len(data) <= budget {
			return textResult(mcpmeta.MarkBudgetApplied(xml.Header + string(data))), nil
		}
		if len(page.Items) <= 1 {
			return errResult("Variable evidence exceeds max_bytes. Increase the budget or narrow file_glob."), nil
		}
		page.Items = page.Items[:len(page.Items)-1]
	}
}

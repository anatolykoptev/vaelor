package gogenfilter

// Detection and pattern-delegation helpers for Filter.

func (f *Filter) matchesAnyPattern(filePath string, patterns []string) bool {
	return anyMatch(filePath, patterns, MatchPattern)
}

// isOptionEnabled reports whether the given filter option is enabled.
func (f *Filter) isOptionEnabled(opt FilterOption) bool {
	_, enabled := f.options[opt]

	return enabled
}

func (f *Filter) shouldFilterWithIncludes(filePath string) (bool, error) {
	return f.shouldFilterByPattern(
		filePath,
		!f.matchesAnyPattern(filePath, f.includePatterns),
	)
}

func (f *Filter) shouldFilterWithExcludes(filePath string) (bool, error) {
	return f.shouldFilterByPattern(
		filePath,
		f.matchesAnyPattern(filePath, f.excludePatterns),
	)
}

func (f *Filter) shouldFilterByPattern(
	filePath string,
	patternMatched bool,
) (bool, error) {
	if patternMatched {
		return true, nil
	}

	return f.shouldFilterByDetection(filePath)
}

func (f *Filter) shouldFilterByDetection(filePath string) (bool, error) {
	result, err := detectReasonFSWithConfig(f.fsys, filePath, f.options, f.sqlcDerivedConfig())
	if err != nil {
		return false, err
	}

	return result.Filtered, nil
}

func (f *Filter) shouldFilterDetailedWithIncludes(filePath string) (FilterResult, error) {
	return f.shouldFilterDetailedByPattern(
		filePath,
		!f.matchesAnyPattern(filePath, f.includePatterns),
		ReasonOutsideScope,
		"excluded by include pattern scope",
	)
}

func (f *Filter) shouldFilterDetailedWithExcludes(filePath string) (FilterResult, error) {
	return f.shouldFilterDetailedByPattern(
		filePath,
		f.matchesAnyPattern(filePath, f.excludePatterns),
		ReasonExcludePattern,
		"matched exclude pattern",
	)
}

func (f *Filter) shouldFilterDetailedByPattern(
	filePath string,
	patternMatched bool,
	reason FilterReason,
	trace string,
) (FilterResult, error) {
	if patternMatched {
		return FilterResult{
			Filtered: true,
			Reason:   reason,
			Path:     filePath,
			Trace:    trace,
		}, nil
	}

	return f.shouldFilterDetailedByDetection(filePath)
}

func (f *Filter) shouldFilterDetailedByDetection(filePath string) (FilterResult, error) {
	return detectReasonFSWithConfig(f.fsys, filePath, f.options, f.sqlcDerivedConfig())
}

// configOrFilenameResult checks config-aware SQLC detection then filename-based
// detection. Returns the result and true if the file is filtered without needing
// to read content. Shared by FilterDetailedAndContent and shouldFilterDetailedByContent.
func (f *Filter) configOrFilenameResult(filePath string) (FilterResult, bool) {
	if reason, ok := configAwareSQLCReason(
		filePath,
		f.sqlcDerivedConfig(),
	); ok &&
		f.isOptionEnabled(FilterSQLC) {
		return FilterResult{
			Filtered: true, Reason: reason, Path: filePath,
			Trace: sqlcConfigTrace,
		}, true
	}

	reason, trace := getFilenameBasedReasonWithTrace(filePath, f.options)
	if reason != ReasonNotFiltered {
		return FilterResult{Filtered: true, Reason: reason, Path: filePath, Trace: trace}, true
	}

	return FilterResult{
		Filtered: false,
		Reason:   ReasonNotFiltered,
		Path:     filePath,
		Trace:    "",
	}, false
}

func (f *Filter) shouldFilterByContent(filePath string, content []byte) (bool, error) {
	if reason, ok := configAwareSQLCReason(
		filePath,
		f.sqlcDerivedConfig(),
	); ok &&
		f.isOptionEnabled(FilterSQLC) {
		return reason != ReasonNotFiltered, nil
	}

	reason := detectReasonFromMap(filePath, string(content), f.options)

	return reason != ReasonNotFiltered, nil
}

func (f *Filter) shouldFilterDetailedByContent(
	filePath string,
	content []byte,
) (FilterResult, error) {
	if result, found := f.configOrFilenameResult(filePath); found {
		return result, nil
	}

	if len(content) > 0 {
		reason, trace := getContentBasedReasonWithTrace(filePath, string(content), f.options)
		if reason != ReasonNotFiltered {
			return FilterResult{Filtered: true, Reason: reason, Path: filePath, Trace: trace}, nil
		}
	}

	return FilterResult{Filtered: false, Reason: ReasonNotFiltered, Path: filePath, Trace: ""}, nil
}

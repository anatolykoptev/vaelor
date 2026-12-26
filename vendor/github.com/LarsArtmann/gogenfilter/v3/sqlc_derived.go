package gogenfilter

import (
	"io/fs"
	"path/filepath"
)

// sqlc derived-config and output-directory logic.

// parseV1AsV2 parses a v1 config and converts it to v2 format.
// v1 uses packages[].path as output dirs; v2 uses sql[].gen.go.out.
func parseV1AsV2(data []byte, configPath string) (*sqlcConfig, *SQLCConfigError) {
	var v1Config sqlcV1Config

	err := unmarshalSQLCYAML(data, &v1Config, configPath, "parsing sqlc v1 config")
	if err != nil {
		return nil, err
	}

	config := &sqlcConfig{Version: v1Config.Version, SQL: nil}

	for _, pkg := range v1Config.Packages {
		if pkg.Path != "" {
			config.SQL = append(config.SQL, sqlcEngine{
				Schema: "",
				Engine: "",
				Gen: sqlcGenConfig{Go: &sqlcGoConfig{
					Package:                "",
					Out:                    pkg.Path,
					OutputBatchFileName:    pkg.OutputBatchFileName,
					OutputDBFileName:       pkg.OutputDBFileName,
					OutputModelsFileName:   pkg.OutputModelsFileName,
					OutputQuerierFileName:  pkg.OutputQuerierFileName,
					OutputCopyfromFileName: pkg.OutputCopyfromFileName,
					OutputFilesSuffix:      pkg.OutputFilesSuffix,
				}, JSON: nil},
				Codegen: nil,
			})
		}
	}

	return config, nil
}

// Fixed output filenames sqlc writes into each configured output directory
// (see sqlc gen.go). They are configurable via the corresponding
// output_*_file_name config keys; the defaults listed here apply when the key
// is absent.
const (
	sqlcFileDB       = "db.go"
	sqlcFileModels   = "models.go"
	sqlcFileQuerier  = "querier.go"
	sqlcFileBatch    = "batch.go"
	sqlcFileCopyfrom = "copyfrom.go"
)

// sqlcDefaultFileNames is the ordered list of fixed output filenames. Order
// matters for test assertions.
//
//nolint:gochecknoglobals // immutable lookup table, not configurable state
var sqlcDefaultFileNames = []string{
	sqlcFileDB,
	sqlcFileModels,
	sqlcFileQuerier,
	sqlcFileBatch,
	sqlcFileCopyfrom,
}

// sqlcCustomFileName returns the config-customized filename for the given
// default name, or empty if not customized.
func sqlcCustomFileName(defaultName string, goCfg *sqlcGoConfig) string {
	switch defaultName {
	case sqlcFileDB:
		return goCfg.OutputDBFileName
	case sqlcFileModels:
		return goCfg.OutputModelsFileName
	case sqlcFileQuerier:
		return goCfg.OutputQuerierFileName
	case sqlcFileBatch:
		return goCfg.OutputBatchFileName
	case sqlcFileCopyfrom:
		return goCfg.OutputCopyfromFileName
	default:
		return ""
	}
}

// configuredSQLCFileNames returns the Go output filenames sqlc writes into a
// configured output dir, resolved from the config (empty → default). Per-query
// <source>.sql.go files are intentionally excluded — they are detected by the
// generic filename pattern, not by config membership.
func configuredSQLCFileNames(goCfg *sqlcGoConfig) []string {
	if goCfg == nil {
		return nil
	}

	names := make([]string, 0, len(sqlcDefaultFileNames))

	for _, def := range sqlcDefaultFileNames {
		if custom := sqlcCustomFileName(def, goCfg); custom != "" {
			names = append(names, custom)
		} else {
			names = append(names, filepath.Base(def))
		}
	}

	return names
}

// extractOutputDirs extracts output directories from a sqlc config's SQL engines.
func extractOutputDirs(config *sqlcConfig, projectRoot string) []string {
	var outputDirs []string

	for _, sqlEngine := range config.SQL {
		// Go output: sql[].gen.go.out
		if sqlEngine.Gen.Go != nil && sqlEngine.Gen.Go.Out != "" {
			outDir := filepath.Join(projectRoot, sqlEngine.Gen.Go.Out)
			outDir = filepath.Clean(outDir)
			outputDirs = append(outputDirs, outDir)
		}

		// JSON output: sql[].gen.json.out
		if sqlEngine.Gen.JSON != nil && sqlEngine.Gen.JSON.Out != "" {
			outDir := filepath.Join(projectRoot, sqlEngine.Gen.JSON.Out)
			outDir = filepath.Clean(outDir)
			outputDirs = append(outputDirs, outDir)
		}

		// Plugin codegen: sql[].codegen[].out
		for _, cg := range sqlEngine.Codegen {
			if cg.Out != "" {
				outDir := filepath.Join(projectRoot, cg.Out)
				outDir = filepath.Clean(outDir)
				outputDirs = append(outputDirs, outDir)
			}
		}
	}

	return outputDirs
}

// sqlcDerivedConfig is the distilled, detection-relevant view of all sqlc
// config(s) in a project. It maps each declared output directory (cleaned,
// slash-separated, relative to the fs root) to the set of filenames sqlc writes
// there — the fixed defaults plus any output_*_file_name customizations.
// It is built once per Filter and cached.
type sqlcDerivedConfig struct {
	// dirFiles: output dir → accepted base filenames (including `.sql.go`
	// per-query names when the dir is a sqlc output dir).
	dirFiles map[string]map[string]bool
}

// sqlcDerivedConfigForFS builds the derived config from all sqlc config files
// reachable in fsys. Paths that don't exist or can't be parsed are skipped;
// a nil (not empty) error means no usable sqlc config was found. Returns the
// derived config and nil even when no configs exist (empty map).
func sqlcDerivedConfigForFS(fsys fs.FS, paths []string) (*sqlcDerivedConfig, *SQLCConfigError) {
	configPaths, err := FindSQLCConfigsFS(fsys, paths)
	if err != nil {
		return nil, err
	}

	derived := &sqlcDerivedConfig{dirFiles: make(map[string]map[string]bool)}

	for configPath := range configPaths {
		config, cfgErr := parseSQLCConfigFS(fsys, configPath)
		if cfgErr != nil {
			return nil, sqlcCollectError(configPath, cfgErr)
		}

		mergeSQLCConfig(derived, config)
	}

	return derived, nil
}

// mergeSQLCConfig folds one sqlc config into the derived config. For each
// Go output dir it records the fixed filenames (defaults + custom names) and
// the per-query ".sql.go" name.
func mergeSQLCConfig(derived *sqlcDerivedConfig, config *sqlcConfig) {
	if config == nil {
		return
	}

	for i := range config.SQL {
		engine := &config.SQL[i]

		goCfg := engine.Gen.Go
		if goCfg == nil || goCfg.Out == "" {
			continue
		}

		outDir := filepath.ToSlash(filepath.Clean(goCfg.Out))

		names := derived.dirFiles[outDir]
		if names == nil {
			names = make(map[string]bool)
			derived.dirFiles[outDir] = names
		}

		for _, name := range configuredSQLCFileNames(goCfg) {
			names[filepath.Base(name)] = true
		}
	}
}

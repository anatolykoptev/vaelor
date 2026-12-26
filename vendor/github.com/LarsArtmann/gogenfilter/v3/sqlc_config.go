package gogenfilter

import (
	"fmt"
	"io/fs"
	"os"

	"github.com/go-faster/yaml"
)

// sqlc config types and YAML parsing helpers.

const (
	sqlcConfigFile    = "sqlc.yaml"
	sqlcConfigFileAlt = "sqlc.yml"
)

// sqlcV1Config represents a sqlc.yaml v1 configuration file structure.
type sqlcV1Config struct {
	Version  string          `yaml:"version"`
	Packages []sqlcV1Package `yaml:"packages"`
}

// sqlcV1Package represents a single package in a v1 sqlc.yaml config.
type sqlcV1Package struct {
	Path string `yaml:"path"` // output directory in v1 format

	OutputBatchFileName    string `yaml:"output_batch_file_name"`
	OutputDBFileName       string `yaml:"output_db_file_name"`
	OutputModelsFileName   string `yaml:"output_models_file_name"`
	OutputQuerierFileName  string `yaml:"output_querier_file_name"`
	OutputCopyfromFileName string `yaml:"output_copyfrom_file_name"`
	OutputFilesSuffix      string `yaml:"output_files_suffix"`
}

// sqlcConfig represents a sqlc.yaml v2 configuration file structure.
type sqlcConfig struct {
	Version string       `yaml:"version"`
	SQL     []sqlcEngine `yaml:"sql"`
}

// sqlcEngine represents a single SQL engine configuration in sqlc.yaml.
type sqlcEngine struct {
	Schema  string        `yaml:"schema"`
	Engine  string        `yaml:"engine"`
	Gen     sqlcGenConfig `yaml:"gen"`
	Codegen []sqlcCodegen `yaml:"codegen"`
}

// sqlcGenConfig represents the generation configuration in sqlc.yaml.
type sqlcGenConfig struct {
	Go   *sqlcGoConfig   `yaml:"go"`
	JSON *sqlcJSONConfig `yaml:"json"`
}

// sqlcGoConfig represents the Go-specific generation configuration.
// The output_*_file_name fields customize the fixed output filenames that sqlc
// writes into the configured output directory (see sqlc gen.go: db.go, models.go,
// querier.go, batch.go, copyfrom.go). Empty means sqlc's default name.
// output_files_suffix is appended to query file names only (e.g. query.sql_gen.go).
type sqlcGoConfig struct {
	Package string `yaml:"package"`
	Out     string `yaml:"out"`

	OutputBatchFileName    string `yaml:"output_batch_file_name"`
	OutputDBFileName       string `yaml:"output_db_file_name"`
	OutputModelsFileName   string `yaml:"output_models_file_name"`
	OutputQuerierFileName  string `yaml:"output_querier_file_name"`
	OutputCopyfromFileName string `yaml:"output_copyfrom_file_name"`
	OutputFilesSuffix      string `yaml:"output_files_suffix"`
}

// sqlcJSONConfig represents the JSON generation configuration.
type sqlcJSONConfig struct {
	Out string `yaml:"out"`
}

// sqlcCodegen represents a plugin-based codegen entry in sqlc.yaml.
type sqlcCodegen struct {
	Out    string `yaml:"out"`
	Plugin string `yaml:"plugin"`
}

// parseSQLCConfig reads and parses a sqlc.yaml file.
func parseSQLCConfig(configPath string) (*sqlcConfig, *SQLCConfigError) {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil, sqlcReadError(configPath, err)
	}

	return unmarshalSQLCConfig(data, configPath)
}

func unmarshalSQLCYAML(data []byte, target any, configPath, errMsg string) *SQLCConfigError {
	err := yaml.Unmarshal(data, target)
	if err != nil {
		return newSQLCConfigError(
			CodeSQLCConfigParse,
			configPath,
			OpSQLCParse,
			errMsg,
			err,
		)
	}

	return nil
}

func unmarshalSQLCConfig(data []byte, configPath string) (*sqlcConfig, *SQLCConfigError) {
	var version struct {
		Version string `yaml:"version"`
	}

	err := unmarshalSQLCYAML(data, &version, configPath, "detecting sqlc config version")
	if err != nil {
		return nil, err
	}

	switch version.Version {
	case "1":
		return parseV1AsV2(data, configPath)
	case "2", "":
		var config sqlcConfig

		err := unmarshalSQLCYAML(data, &config, configPath, "parsing sqlc config")
		if err != nil {
			return nil, err
		}

		return &config, nil
	default:
		return nil, newSQLCConfigError(
			CodeSQLCConfigParse,
			configPath,
			OpSQLCParse,
			fmt.Sprintf("unsupported sqlc config version %q", version.Version),
			nil,
		)
	}
}

// parseSQLCConfigFS reads and parses a sqlc.yaml file from the given filesystem.
func parseSQLCConfigFS(fsys fs.FS, configPath string) (*sqlcConfig, *SQLCConfigError) {
	data, err := fs.ReadFile(fsys, configPath)
	if err != nil {
		return nil, sqlcReadError(configPath, err)
	}

	return unmarshalSQLCConfig(data, configPath)
}

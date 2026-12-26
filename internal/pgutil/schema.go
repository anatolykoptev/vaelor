package pgutil

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	sqlStateQueryCanceled    = "57014"
	sqlStateLockNotAvailable = "55P03"
)

// SchemaQuerier is the minimal pool surface a store's EnsureSchema needs.
// *pgxpool.Pool satisfies it; tests inject a fake.
type SchemaQuerier interface {
	QueryExecer
	Begin(ctx context.Context) (pgx.Tx, error)
}

// SchemaKind identifies the object a schema DDL statement creates.
type SchemaKind string

// Statement kinds recognized by ParseSchemaStatement.
const (
	SchemaExtension SchemaKind = "extension"
	SchemaTable     SchemaKind = "table"
	SchemaIndex     SchemaKind = "index"
	SchemaColumn    SchemaKind = "column"
)

// SchemaStatement holds the names needed for a statement's catalog check.
type SchemaStatement struct {
	Kind   SchemaKind
	Name   string // extension/index name
	Table  string // bare table name, without the public. prefix
	Column string
}

var (
	reCreateExtension = regexp.MustCompile(`(?i)^\s*CREATE\s+EXTENSION\s+IF\s+NOT\s+EXISTS\s+(\S+)`)
	reCreateTable     = regexp.MustCompile(`(?i)^\s*CREATE\s+TABLE\s+IF\s+NOT\s+EXISTS\s+(\S+)`)
	reCreateIndex     = regexp.MustCompile(`(?i)^\s*CREATE\s+INDEX\s+IF\s+NOT\s+EXISTS\s+(\S+)\s+ON\s+(\S+)`)
	reAlterTableCol   = regexp.MustCompile(`(?i)^\s*ALTER\s+TABLE\s+(\S+)\s+ADD\s+COLUMN\s+IF\s+NOT\s+EXISTS\s+(\S+)`)
	reSQLComment      = regexp.MustCompile(`--[^\n]*`)
)

// SplitSchemaSQL splits a multi-statement DDL string on semicolons and trims
// leading/trailing whitespace from each part; internal whitespace is preserved.
// SQL line comments are stripped first so a comment trailing a semicolon does
// not leak into the next statement. Semicolons inside literals or function
// bodies are not supported.
func SplitSchemaSQL(sql string) []string {
	sql = reSQLComment.ReplaceAllString(sql, "")
	parts := strings.Split(sql, ";")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		out = append(out, p)
	}
	return out
}

// ParseSchemaStatement classifies a single DDL statement and extracts the names
// needed for its catalog existence check.
func ParseSchemaStatement(stmt string) (SchemaStatement, error) {
	if m := reCreateExtension.FindStringSubmatch(stmt); m != nil {
		return SchemaStatement{Kind: SchemaExtension, Name: m[1]}, nil
	}
	if m := reCreateTable.FindStringSubmatch(stmt); m != nil {
		return SchemaStatement{Kind: SchemaTable, Table: normalizeTable(m[1])}, nil
	}
	if m := reCreateIndex.FindStringSubmatch(stmt); m != nil {
		return SchemaStatement{Kind: SchemaIndex, Name: m[1], Table: normalizeTable(m[2])}, nil
	}
	if m := reAlterTableCol.FindStringSubmatch(stmt); m != nil {
		return SchemaStatement{Kind: SchemaColumn, Table: normalizeTable(m[1]), Column: m[2]}, nil
	}
	return SchemaStatement{}, fmt.Errorf("unrecognized schema statement: %.80s", stmt)
}

// Describe names the statement's effect for error messages.
func (st SchemaStatement) Describe() string {
	switch st.Kind {
	case SchemaTable:
		return "create table " + st.Table
	case SchemaColumn:
		return "add column " + st.Column
	default:
		return "create " + string(st.Kind) + " " + st.Name
	}
}

// SchemaObjectExists reports whether the object st creates is already present.
func SchemaObjectExists(ctx context.Context, q QueryExecer, st SchemaStatement) (bool, error) {
	switch st.Kind {
	case SchemaExtension:
		return VectorExtensionExists(ctx, q)
	case SchemaTable:
		return TableExists(ctx, q, st.Table)
	case SchemaIndex:
		return IndexExists(ctx, q, st.Table, st.Name)
	case SchemaColumn:
		return ColumnExists(ctx, q, st.Table, st.Column)
	default:
		return false, fmt.Errorf("unknown schema statement kind: %q", st.Kind)
	}
}

// SchemaAction is one CREATE/ALTER statement that needs to run on the cold path.
type SchemaAction struct {
	SQL               string
	Desc              string
	NeedsIndexTimeout bool // true for CREATE INDEX (needs raised statement_timeout)
}

// ApplySchemaActions runs the actions in order in one transaction with a 3s
// lock_timeout. statement_timeout is raised to 120s from the first index build
// onward. With no actions it does not open a transaction.
func ApplySchemaActions(ctx context.Context, q SchemaQuerier, actions []SchemaAction) error {
	if len(actions) == 0 {
		return nil
	}
	tx, err := q.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin schema tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '3s'"); err != nil {
		return fmt.Errorf("set lock_timeout: %w", err)
	}

	idxTimeoutSet := false
	for _, a := range actions {
		if a.NeedsIndexTimeout && !idxTimeoutSet {
			if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '120s'"); err != nil {
				return fmt.Errorf("set statement_timeout: %w", err)
			}
			idxTimeoutSet = true
		}
		if _, err := tx.Exec(ctx, a.SQL); err != nil {
			return fmt.Errorf("%s: %w", a.Desc, err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit schema tx: %w", err)
	}
	return nil
}

// KeyedPairValues builds the "($2,$3),($4,$5),..." tuples and the arguments for
// a statement that binds key as $1 and matches (left[i], right[i]) pairs in an
// IN (VALUES ...) list. left and right must have equal length.
func KeyedPairValues(key string, left, right []string) (string, []any) {
	var b strings.Builder
	args := make([]any, 0, 1+len(left)*2)
	args = append(args, key)
	for i := range left {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "($%d,$%d)", len(args)+1, len(args)+2)
		args = append(args, left[i], right[i])
	}
	return b.String(), args
}

// normalizeTable strips a 'public.' schema prefix if present. All catalog
// probes use 'public' as the schema, so they only need the bare table name.
func normalizeTable(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, `"`)
	return strings.TrimPrefix(s, "public.")
}

// SchemaOutcome maps a schema-init error to a metric label.
//   - SQLSTATE 57014 (query_canceled) -> timeout
//   - SQLSTATE 55P03 (lock_not_available) -> lock_timeout
//   - everything else -> error
func SchemaOutcome(err error) string {
	if err == nil {
		return "ok"
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case sqlStateQueryCanceled:
			return "timeout"
		case sqlStateLockNotAvailable:
			return "lock_timeout"
		}
	}
	return "error"
}

// VectorExtensionExists reports whether the pgvector extension is installed.
func VectorExtensionExists(ctx context.Context, q QueryExecer) (bool, error) {
	return RowExists(ctx, q, "SELECT 1 FROM pg_extension WHERE extname = 'vector'")
}

// TableExists reports whether a public table exists.
func TableExists(ctx context.Context, q QueryExecer, table string) (bool, error) {
	return RowExists(ctx, q, "SELECT 1 FROM information_schema.tables WHERE table_schema = 'public' AND table_name = $1", table)
}

// ColumnExists reports whether a public table has the column.
func ColumnExists(ctx context.Context, q QueryExecer, table, column string) (bool, error) {
	return RowExists(ctx, q, "SELECT 1 FROM information_schema.columns WHERE table_schema = 'public' AND table_name = $1 AND column_name = $2", table, column)
}

// IndexExists reports whether a public table has the index.
func IndexExists(ctx context.Context, q QueryExecer, table, index string) (bool, error) {
	return RowExists(ctx, q, "SELECT 1 FROM pg_indexes WHERE schemaname = 'public' AND tablename = $1 AND indexname = $2", table, index)
}

// TableOwnedByCurrentUser reports whether the connected role owns a public table.
func TableOwnedByCurrentUser(ctx context.Context, q QueryExecer, table string) (bool, error) {
	return RowExists(ctx, q, "SELECT 1 FROM pg_tables WHERE schemaname = 'public' AND tablename = $1 AND tableowner = current_user", table)
}

// RowExists runs a "SELECT 1 ..." probe and reports whether it returned a row.
func RowExists(ctx context.Context, q QueryExecer, sql string, args ...any) (bool, error) {
	var one int
	err := q.QueryRow(ctx, sql, args...).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

package designmd

import (
	"context"

	"github.com/anatolykoptev/vaelor/internal/pgutil"
)

// schemaStatements holds the individual DDL statements from schemaSQL.
var schemaStatements = pgutil.SplitSchemaSQL(schemaSQL)

type tableState struct {
	existed bool
	ownerOK bool
}

// runEnsureSchema is the actual schema-init work.
func (s *Store) runEnsureSchema(ctx context.Context) error {
	tables := make(map[string]*tableState)
	var queue []pgutil.SchemaAction

	for _, stmt := range schemaStatements {
		p, err := pgutil.ParseSchemaStatement(stmt)
		if err != nil {
			return err
		}
		if st := tables[p.Table]; p.Kind == pgutil.SchemaColumn && st != nil && !st.existed {
			continue // the queued CREATE TABLE already includes the column
		}
		exists, err := pgutil.SchemaObjectExists(ctx, s.schema, p)
		if err != nil {
			return err
		}
		if p.Kind == pgutil.SchemaTable {
			tables[p.Table] = &tableState{existed: exists}
		}
		if !exists {
			queue = append(queue, pgutil.SchemaAction{
				SQL:               stmt,
				Desc:              describeStatement(p),
				NeedsIndexTimeout: p.Kind == pgutil.SchemaIndex,
			})
		}
	}

	for name, st := range tables {
		if !st.existed {
			continue
		}
		ok, err := pgutil.TableOwnedByCurrentUser(ctx, s.schema, name)
		if err != nil {
			return err
		}
		st.ownerOK = ok
	}

	if err := pgutil.ApplySchemaActions(ctx, s.schema, queue); err != nil {
		return err
	}

	s.transferOwnership(ctx, tables)
	return nil
}

// describeStatement qualifies columns with their table in error messages.
func describeStatement(p pgutil.SchemaStatement) string {
	if p.Kind == pgutil.SchemaColumn {
		return "add column " + p.Table + "." + p.Column
	}
	return p.Describe()
}

func (s *Store) transferOwnership(ctx context.Context, tables map[string]*tableState) {
	for name, st := range tables {
		if st.existed && !st.ownerOK {
			pgutil.TransferOwnership(ctx, s.schema, "designmd", "public."+name)
		}
	}
}

package hubbackup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// RestoredAtKey is the setting that says when this Hub was restored from a backup (see orchestrator.WaitingForNode).
const RestoredAtKey = "hub_restored_at"

// Schema is what is needed to make the database's tables again. The Hub makes the copy itself, because its own
// PostgreSQL comes without pg_dump.
type Schema struct {
	Sequences []Sequence `json:"sequences"`
	Tables    []Table    `json:"tables"`
	// Later are the constraints and indexes, made once the rows are in.
	Later []string `json:"later"`
}

type Sequence struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Start   int64  `json:"start"`
	Step    int64  `json:"step"`
	Last    int64  `json:"last"`
	Called  bool   `json:"called"`
	OwnedBy string `json:"owned_by,omitempty"` // "table"."column"
}

type Table struct {
	Name    string   `json:"name"`
	Columns []Column `json:"columns"`
}

type Column struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	NotNull bool   `json:"not_null,omitempty"`
	Default string `json:"default,omitempty"`
}

func quote(name string) string { return pgx.Identifier{name}.Sanitize() }

var errNoTables = errors.New("the database has no tables")

// notOurs leaves out what an extension brought along.
const notOurs = `NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = %s.oid AND d.deptype = 'e')`

// readSchema describes the public schema. It fails on anything a backup could not bring back.
func readSchema(ctx context.Context, tx pgx.Tx) (Schema, error) {
	var s Schema
	odd, err := collect[string](ctx, tx, `
		SELECT 'the relation ' || c.relname FROM pg_class c
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('v','m','p','f') AND `+fmt.Sprintf(notOurs, "c")+`
		UNION ALL SELECT 'the trigger ' || t.tgname FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid
		WHERE c.relnamespace = 'public'::regnamespace AND NOT t.tgisinternal
		UNION ALL SELECT 'the function ' || p.proname FROM pg_proc p
		WHERE p.pronamespace = 'public'::regnamespace AND `+fmt.Sprintf(notOurs, "p")+`
		UNION ALL SELECT 'the type ' || t.typname FROM pg_type t
		WHERE t.typnamespace = 'public'::regnamespace AND t.typtype IN ('e','d','r') AND `+fmt.Sprintf(notOurs, "t")+`
		UNION ALL SELECT 'the column ' || c.relname || '.' || a.attname FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'r' AND a.attnum > 0 AND NOT a.attisdropped
		  AND (a.attidentity <> '' OR a.attgenerated <> '')`)
	if err != nil {
		return s, err
	}
	if len(odd) > 0 {
		return s, fmt.Errorf("the database has something a backup can't hold: %s", strings.Join(odd, ", "))
	}

	rows, err := tx.Query(ctx, `
		SELECT c.relname, format_type(q.seqtypid, NULL), q.seqstart, q.seqincrement,
		       COALESCE((SELECT quote_ident(t.relname) || '.' || quote_ident(a.attname) FROM pg_depend d
		                 JOIN pg_class t ON t.oid = d.refobjid JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = d.refobjsubid
		                 WHERE d.objid = c.oid AND d.classid = 'pg_class'::regclass AND d.refclassid = 'pg_class'::regclass AND d.deptype = 'a'), '')
		FROM pg_class c JOIN pg_sequence q ON q.seqrelid = c.oid
		WHERE c.relnamespace = 'public'::regnamespace AND `+fmt.Sprintf(notOurs, "c")+` ORDER BY c.relname`)
	if err != nil {
		return s, err
	}
	s.Sequences, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (q Sequence, err error) {
		return q, r.Scan(&q.Name, &q.Type, &q.Start, &q.Step, &q.OwnedBy)
	})
	if err != nil {
		return s, err
	}
	for i := range s.Sequences {
		q := &s.Sequences[i]
		if err := tx.QueryRow(ctx, "SELECT last_value, is_called FROM public."+quote(q.Name)).Scan(&q.Last, &q.Called); err != nil {
			return s, err
		}
	}

	rows, err = tx.Query(ctx, `
		SELECT c.relname, a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull, COALESCE(pg_get_expr(d.adbin, d.adrelid), '')
		FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid LEFT JOIN pg_attrdef d ON d.adrelid = c.oid AND d.adnum = a.attnum
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'r' AND a.attnum > 0 AND NOT a.attisdropped AND `+fmt.Sprintf(notOurs, "c")+`
		ORDER BY c.relname, a.attnum`)
	if err != nil {
		return s, err
	}
	var table string
	var col Column
	if _, err := pgx.ForEachRow(rows, []any{&table, &col.Name, &col.Type, &col.NotNull, &col.Default}, func() error {
		if n := len(s.Tables); n == 0 || s.Tables[n-1].Name != table {
			s.Tables = append(s.Tables, Table{Name: table})
		}
		t := &s.Tables[len(s.Tables)-1]
		t.Columns = append(t.Columns, col)
		return nil
	}); err != nil {
		return s, err
	}
	if len(s.Tables) == 0 {
		return s, errNoTables
	}

	// Foreign keys last: they need the keys they point at.
	s.Later, err = collect[string](ctx, tx, `
		SELECT sql FROM (
			SELECT CASE k.contype WHEN 'f' THEN 3 ELSE 1 END AS step, k.conname AS name,
			       format('ALTER TABLE public.%I ADD CONSTRAINT %I %s', c.relname, k.conname, pg_get_constraintdef(k.oid)) AS sql
			FROM pg_constraint k JOIN pg_class c ON c.oid = k.conrelid
			WHERE c.relnamespace = 'public'::regnamespace AND k.contype IN ('p','u','c','x','f') AND `+fmt.Sprintf(notOurs, "c")+`
			UNION ALL
			SELECT 2, i.relname, pg_get_indexdef(x.indexrelid)
			FROM pg_index x JOIN pg_class i ON i.oid = x.indexrelid JOIN pg_class c ON c.oid = x.indrelid
			WHERE c.relnamespace = 'public'::regnamespace AND `+fmt.Sprintf(notOurs, "c")+`
			  AND NOT EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conindid = x.indexrelid AND k.contype IN ('p','u','x'))
		) q ORDER BY step, name`)
	return s, err
}

func collect[T any](ctx context.Context, tx pgx.Tx, sql string) ([]T, error) {
	rows, err := tx.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[T])
}

func (t Table) copySQL(direction string) string {
	cols := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		cols[i] = quote(c.Name)
	}
	return fmt.Sprintf("COPY public.%s (%s) %s (FORMAT binary)", quote(t.Name), strings.Join(cols, ", "), direction)
}

// Write makes a backup of the database at dsn. The Hub keeps working meanwhile: everything is read as it was at one
// moment.
func Write(ctx context.Context, w io.Writer, dsn string, k Key, h Header) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if h.Schema, err = readSchema(ctx, tx); err != nil {
		return err
	}
	a, err := newWriter(w, k, h)
	if err != nil {
		return err
	}
	end := trailer{Rows: map[string]int64{}}
	for i, t := range h.Schema.Tables {
		tw := &tableWriter{a: a, table: i}
		tag, err := conn.PgConn().CopyTo(ctx, tw, t.copySQL("TO STDOUT"))
		if err == nil {
			err = tw.Close()
		}
		if err != nil {
			return fmt.Errorf("copying %s: %w", t.Name, err)
		}
		end.Rows[t.Name] = tag.RowsAffected()
	}
	return a.finish(end)
}

// Restore replaces everything in the database at dsn with the backup (a file of size bytes), or changes nothing if any of it fails.
func (a *Archive) Restore(ctx context.Context, dsn string, size int64, now time.Time) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))

	old, err := readSchema(ctx, tx)
	if err != nil && !errors.Is(err, errNoTables) {
		return err
	}
	var steps []string
	for _, t := range old.Tables {
		steps = append(steps, "DROP TABLE public."+quote(t.Name)+" CASCADE")
	}
	for _, q := range old.Sequences {
		steps = append(steps, "DROP SEQUENCE IF EXISTS public."+quote(q.Name)+" CASCADE")
	}
	for _, q := range a.Schema.Sequences {
		steps = append(steps, fmt.Sprintf("CREATE SEQUENCE public.%s AS %s START WITH %d INCREMENT BY %d", quote(q.Name), q.Type, q.Start, q.Step))
	}
	for _, t := range a.Schema.Tables {
		cols := make([]string, len(t.Columns))
		for i, c := range t.Columns {
			cols[i] = quote(c.Name) + " " + c.Type
			if c.Default != "" {
				cols[i] += " DEFAULT " + c.Default
			}
			if c.NotNull {
				cols[i] += " NOT NULL"
			}
		}
		steps = append(steps, fmt.Sprintf("CREATE TABLE public.%s (%s)", quote(t.Name), strings.Join(cols, ", ")))
	}
	run := func(steps []string) error {
		for _, sql := range steps {
			if _, err := tx.Exec(ctx, sql); err != nil {
				return fmt.Errorf("%s: %w", sql, err)
			}
		}
		return nil
	}
	if err := run(steps); err != nil {
		return err
	}

	got := map[string]int64{}
	for i, t := range a.Schema.Tables {
		tag, err := conn.PgConn().CopyFrom(ctx, a.table(i), t.copySQL("FROM STDIN"))
		if err != nil {
			return fmt.Errorf("filling %s: %w", t.Name, err)
		}
		got[t.Name] = tag.RowsAffected()
	}
	end, err := a.end()
	if err != nil {
		return err
	}
	for _, t := range a.Schema.Tables {
		if got[t.Name] != end.Rows[t.Name] {
			return fmt.Errorf("%s has %d rows instead of %d", t.Name, got[t.Name], end.Rows[t.Name])
		}
	}

	steps = slices.Clone(a.Schema.Later)
	for _, q := range a.Schema.Sequences {
		if q.OwnedBy != "" {
			steps = append(steps, fmt.Sprintf("ALTER SEQUENCE public.%s OWNED BY public.%s", quote(q.Name), q.OwnedBy))
		}
		steps = append(steps, fmt.Sprintf("SELECT setval('public.%s', %d, %t)", strings.ReplaceAll(quote(q.Name), "'", "''"), q.Last, q.Called))
	}
	if err := run(steps); err != nil {
		return err
	}
	// Work that was waiting when the backup was made is long done or no longer wanted.
	if _, err := tx.Exec(ctx, `UPDATE jobs SET status = 'cancelled', completed_at = $1, environment = NULL,
		logs = COALESCE(logs, '') || E'\nCancelled: the Hub was restored from a backup made before this ran.'
		WHERE status IN ('pending', 'running')`, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO settings (key, value, updated_at) VALUES ($1, $2, $3)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = EXCLUDED.updated_at`,
		RestoredAtKey, now.UTC().Format(time.RFC3339), now); err != nil {
		return err
	}
	// A backup can't list itself, and nodes delete what the Hub doesn't list. This one has just proven its worth.
	if _, err := tx.Exec(ctx, `INSERT INTO hub_backups (name, created_at, size_bytes, sha256, key_id, hub_version, copies, alerted)
		VALUES ($1, $2, $3, '', $4, $5, '[]', true) ON CONFLICT DO NOTHING`,
		FileName(a.CreatedAt), a.CreatedAt, size, a.KeyID, a.HubVersion); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// WaitFor waits until the database at dsn answers.
func WaitFor(ctx context.Context, dsn string, atMost time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, atMost)
	defer cancel()
	for {
		conn, err := pgx.Connect(ctx, dsn)
		if err == nil {
			return conn.Close(ctx)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the database did not start: %w", err)
		case <-time.After(time.Second):
		}
	}
}

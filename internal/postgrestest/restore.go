package postgrestest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// stampPooled records what a just-created copy of the template looks like.
func stampPooled(base, name string) error {
	return onDatabase(base, name, func(ctx context.Context, conn *pgx.Conn) error {
		structure, err := structureOf(ctx, conn)
		if err != nil {
			return err
		}
		contents, err := contentsOf(ctx, conn)
		if err != nil {
			return err
		}
		return writeStamp(name, stamp{CreatedAt: time.Now().UTC(), Structure: structure, Contents: contents})
	})
}

// restore brings a claimed database back to its stamp. It returns errChanged
// when that is impossible: the structure was changed, sessions of the
// previous user will not go away, the stamp is missing, or the result does
// not match.
func restore(base, name string) error {
	err := onDatabase(base, name, func(ctx context.Context, conn *pgx.Conn) error {
		// First, so nothing can write behind the checks below. Autovacuum
		// workers are left alone: they change no data and give way to locks.
		if err := endOtherSessions(ctx, conn); err != nil {
			return err
		}
		var comment string
		if err := conn.QueryRow(ctx, "SELECT coalesce(shobj_description(oid, 'pg_database'), '') FROM pg_database WHERE datname = current_database()").Scan(&comment); err != nil {
			return fmt.Errorf("read stamp: %w", err)
		}
		var want stamp
		if err := json.Unmarshal([]byte(comment), &want); err != nil || want.Structure == "" || len(want.Contents) == 0 {
			return fmt.Errorf("%w: no stamp, its creator died", errChanged)
		}
		structure, err := structureOf(ctx, conn)
		if err != nil {
			return err
		}
		if structure != want.Structure {
			return fmt.Errorf("%w: structure", errChanged)
		}
		if err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, resetSQL)
			return err
		}); err != nil {
			return fmt.Errorf("reset contents: %w", err)
		}
		contents, err := contentsOf(ctx, conn)
		if err != nil {
			return err
		}
		var same bool
		if err := conn.QueryRow(ctx, "SELECT $1::text::jsonb = $2::text::jsonb", string(contents), string(want.Contents)).Scan(&same); err != nil {
			return fmt.Errorf("compare contents: %w", err)
		}
		if !same {
			return fmt.Errorf("%w: contents after the reset", errChanged)
		}
		return nil
	})
	switch pgCode(err) {
	case "3D000": // dropped between listing and locking
		return fmt.Errorf("%w: it no longer exists", errChanged)
	case "55000": // invalid: the server went down during its DROP DATABASE
		return fmt.Errorf("%w: %w", errChanged, err)
	}
	return err
}

// endOtherSessions returns once nobody else is connected to conn's database.
// What counts is that they are gone, not what pg_terminate_backend returns:
// that is false, too, for a session that ended by itself a moment before.
func endOtherSessions(ctx context.Context, conn *pgx.Conn) error {
	const others = ` FROM pg_stat_activity WHERE datname = current_database()
		AND pid <> pg_backend_pid() AND backend_type <> 'autovacuum worker'`
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var remaining int
		if err := conn.QueryRow(ctx, "SELECT count(*)"+others).Scan(&remaining); err != nil {
			return fmt.Errorf("list sessions of the previous user: %w", err)
		}
		if remaining == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: %d sessions of the previous user will not end", errChanged, remaining)
		}
		if _, err := conn.Exec(ctx, "SELECT pg_terminate_backend(pid)"+others); err != nil {
			return fmt.Errorf("end sessions of the previous user: %w", err)
		}
	}
}

// onDatabase runs fn on a short-lived connection of its own to database name,
// with the settings that affect how values are printed fixed, so every stamp
// is comparable.
func onDatabase(base, name string, fn func(context.Context, *pgx.Conn) error) (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	u, err := urlOf(base, name)
	if err != nil {
		return err
	}
	cfg, err := pgx.ParseConfig(u)
	if err != nil {
		return errors.New("postgrestest: parse database url: malformed")
	}
	cfg.RuntimeParams["timezone"] = "UTC"
	cfg.RuntimeParams["search_path"] = "pg_catalog"
	var conn *pgx.Conn
	if err := retryTooManyConnections(func() error {
		conn, err = pgx.ConnectConfig(ctx, cfg)
		return err
	}); err != nil {
		return fmt.Errorf("postgrestest: connect to %s: %w", name, err)
	}
	defer func() { err = errors.Join(err, conn.Close(context.WithoutCancel(ctx))) }()
	if err := fn(ctx, conn); err != nil {
		return fmt.Errorf("postgrestest: %s: %w", name, err)
	}
	return nil
}

// structureOf digests every catalog row a test could add, remove or change:
// tables, columns, defaults, constraints, indexes, triggers (including
// whether they are enabled, and the internal ones behind foreign keys),
// functions, types, sequences' parameters, partitions, policies, grants,
// owners, comments, the database's own ACL and ALTER DATABASE / ALTER ROLE ...
// IN DATABASE settings. A signature is only ever compared with an earlier one
// of the same database, so rows are digested whole, OIDs included; anything
// recreated, even identically, counts as changed.
func structureOf(ctx context.Context, conn *pgx.Conn) (string, error) {
	var digest string
	if err := conn.QueryRow(ctx, structureSQL).Scan(&digest); err != nil {
		return "", fmt.Errorf("structure signature: %w", err)
	}
	return digest, nil
}

// structureSQL: objects of the system itself have OIDs below 16384; of those,
// functions and relations are included when they carry an ACL. Temporary
// objects are left out (they end with their session). The columns removed from
// pg_class and pg_index change through TRUNCATE, VACUUM and ANALYZE.
var structureSQL = func() string {
	const user = "oid >= 16384"
	parts := []struct{ catalog, row, where string }{
		{"pg_namespace", "x::text", "NOT oid IN (SELECT oid FROM temp_ns)"},
		{"pg_class", `(to_jsonb(x) - '{relfilenode,relpages,reltuples,relallvisible,relallfrozen,relfrozenxid,relminmxid}'::text[])::text`,
			"(oid >= 16384 OR relacl IS NOT NULL) AND NOT relnamespace IN (SELECT oid FROM temp_ns)"},
		{"pg_attribute", "x::text", "(attrelid >= 16384 OR attacl IS NOT NULL) AND NOT attrelid IN (SELECT oid FROM temp_rel)"},
		{"pg_attrdef", "x::text", "NOT adrelid IN (SELECT oid FROM temp_rel)"},
		{"pg_constraint", "x::text", user + " AND NOT connamespace IN (SELECT oid FROM temp_ns)"},
		{"pg_index", "(to_jsonb(x) - 'indcheckxmin')::text", "indexrelid >= 16384 AND NOT indexrelid IN (SELECT oid FROM temp_rel)"},
		{"pg_trigger", "x::text", "NOT tgrelid IN (SELECT oid FROM temp_rel)"},
		{"pg_rewrite", "x::text", user + " AND NOT ev_class IN (SELECT oid FROM temp_rel)"},
		{"pg_proc", "x::text", "(oid >= 16384 OR proacl IS NOT NULL) AND NOT pronamespace IN (SELECT oid FROM temp_ns)"},
		{"pg_type", "x::text", "(oid >= 16384 OR typacl IS NOT NULL) AND NOT typnamespace IN (SELECT oid FROM temp_ns)"},
		{"pg_sequence", "x::text", "NOT seqrelid IN (SELECT oid FROM temp_rel)"},
		{"pg_inherits", "x::text", "NOT inhrelid IN (SELECT oid FROM temp_rel)"},
		{"pg_partitioned_table", "x::text", "NOT partrelid IN (SELECT oid FROM temp_rel)"},
		{"pg_description", "x::text", "objoid >= 16384"},
		{"pg_enum", "x::text", "true"},
		{"pg_policy", "x::text", "true"},
		{"pg_default_acl", "x::text", "true"},
		{"pg_extension", "x::text", "true"},
		{"pg_event_trigger", "x::text", "true"},
		{"pg_publication", "x::text", "true"},
		{"pg_publication_rel", "x::text", "true"},
		{"pg_publication_namespace", "x::text", "true"},
		{"pg_statistic_ext", "x::text", "true"},
		{"pg_foreign_data_wrapper", "x::text", "true"},
		{"pg_foreign_server", "x::text", "true"},
		{"pg_largeobject_metadata", "x::text", "true"},
		{"pg_cast", "x::text", user},
		{"pg_operator", "x::text", user},
		{"pg_opclass", "x::text", user},
		{"pg_collation", "x::text", user},
		{"pg_language", "x::text", "true"},
		{"pg_db_role_setting", "x::text", "setdatabase = (SELECT oid FROM pg_database WHERE datname = current_database())"},
		{"pg_database", "concat_ws(' ', datdba, datacl, datconnlimit, datallowconn, datistemplate)", "datname = current_database()"},
		{"pg_prepared_xacts", "gid", "database = current_database()"},
		{"pg_replication_slots", "slot_name::text", "database = current_database()"},
	}
	selects := make([]string, len(parts))
	for i, p := range parts {
		selects[i] = fmt.Sprintf("SELECT '%s ' || %s AS line FROM pg_catalog.%s x WHERE %s", p.catalog, p.row, p.catalog, p.where)
	}
	return `WITH temp_ns AS MATERIALIZED (SELECT oid FROM pg_namespace WHERE nspname ~ '^pg_(toast_)?temp_'),
	temp_rel AS MATERIALIZED (SELECT oid FROM pg_class WHERE relnamespace IN (SELECT oid FROM temp_ns))
	SELECT md5(string_agg(line, E'\n' ORDER BY line COLLATE "C")) FROM (` + strings.Join(selects, "\nUNION ALL\n") + ") lines"
}()

// contentsOf returns the rows of every table that has any and the position of
// every sequence, as JSON. Only for a new or just-reset
// database: it reads whole tables.
func contentsOf(ctx context.Context, conn *pgx.Conn) (json.RawMessage, error) {
	if _, err := conn.Exec(ctx, contentsSQL); err != nil {
		return nil, fmt.Errorf("read contents: %w", err)
	}
	var contents string
	if err := conn.QueryRow(ctx, "SELECT current_setting('ledger_test.contents')").Scan(&contents); err != nil {
		return nil, fmt.Errorf("read contents: %w", err)
	}
	return json.RawMessage(contents), nil
}

// userTables lists every ordinary and partitioned table outside the system
// schemas; partitions are reached through their parent.
const userTables = `SELECT c.oid, format('%I.%I', n.nspname, c.relname) AS name
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p') AND NOT c.relispartition AND c.oid >= 16384
		  AND n.nspname !~ '^pg_(toast_)?temp_' ORDER BY 2`

const userSequences = `SELECT s.seqrelid, format('%I.%I', n.nspname, c.relname) AS name
		FROM pg_sequence s JOIN pg_class c ON c.oid = s.seqrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname !~ '^pg_(toast_)?temp_' ORDER BY 2`

// contentsSQL reads a sequence's position from the sequence itself:
// pg_sequence_last_value is NULL both for one never used and for one moved by
// setval(..., false) or RESTART WITH.
const contentsSQL = `DO $$
DECLARE
	r record;
	position jsonb;
	found_rows jsonb;
	all_rows jsonb := '{}';
	positions jsonb := '{}';
BEGIN
	FOR r IN ` + userTables + ` LOOP
		EXECUTE format('SELECT jsonb_agg(to_jsonb(t) ORDER BY to_jsonb(t)::text COLLATE "C") FROM %s t', r.name) INTO found_rows;
		IF found_rows IS NOT NULL THEN
			all_rows := all_rows || jsonb_build_object(r.name, found_rows);
		END IF;
	END LOOP;
	FOR r IN ` + userSequences + ` LOOP
		EXECUTE format('SELECT jsonb_build_object(''last_value'', last_value, ''is_called'', is_called) FROM %s', r.name) INTO STRICT position;
		positions := positions || jsonb_build_object(r.name, position);
	END LOOP;
	PERFORM set_config('ledger_test.contents', jsonb_build_object('rows', all_rows, 'sequences', positions)::text, false);
END $$`

// resetSQL empties the tables that were used and puts back the rows and
// sequence positions of the stamp. TRUNCATE rather than DELETE, because dead
// rows and the size of the files would carry over into the next test's query
// plans, as would the planner statistics removed at the end. For the same
// reason "used" is not "has rows": a rolled back or deleted row leaves the
// file grown, and VACUUM or ANALYZE of an empty table leaves reltuples 0,
// which the planner treats differently from a new table's -1. Untouched
// tables are skipped: TRUNCATE gives a table and each of its indexes new
// files, whereas this check costs microseconds.
const resetSQL = `DO $$
DECLARE
	r record;
	wanted jsonb;
	used boolean;
	targets text[] := '{}';
	column_list text;
BEGIN
	SELECT shobj_description(oid, 'pg_database')::jsonb -> 'contents' INTO STRICT wanted
	FROM pg_database WHERE datname = current_database();
	PERFORM set_config('session_replication_role', 'replica', true);
	FOR r IN ` + userTables + ` LOOP
		-- pg_partition_tree returns nothing for a table without partitions.
		SELECT EXISTS (SELECT 1 FROM pg_class c
			WHERE (c.oid = r.oid OR c.oid IN (SELECT relid FROM pg_partition_tree(r.oid)))
			  AND c.relkind = 'r' AND (pg_relation_size(c.oid) > 0 OR c.reltuples >= 0)) INTO used;
		IF used OR wanted -> 'rows' ? r.name THEN
			targets := targets || r.name;
		END IF;
	END LOOP;
	IF cardinality(targets) > 0 THEN
		EXECUTE 'TRUNCATE ' || array_to_string(targets, ', ') || ' CASCADE';
	END IF;
	FOR r IN SELECT key AS name, value AS content FROM jsonb_each(wanted -> 'rows') LOOP
		SELECT string_agg(quote_ident(attname), ', ' ORDER BY attnum) INTO STRICT column_list
		FROM pg_attribute WHERE attrelid = r.name::regclass AND attnum > 0 AND NOT attisdropped AND attgenerated = '';
		EXECUTE format('INSERT INTO %s (%s) OVERRIDING SYSTEM VALUE SELECT %s FROM jsonb_populate_recordset(NULL::%s, $1)',
			r.name, column_list, column_list, r.name) USING r.content;
	END LOOP;
	FOR r IN ` + userSequences + ` LOOP
		PERFORM setval(r.seqrelid::regclass, (wanted -> 'sequences' -> r.name ->> 'last_value')::bigint,
			(wanted -> 'sequences' -> r.name ->> 'is_called')::boolean);
	END LOOP;
	DELETE FROM pg_statistic WHERE starelid >= 16384;
END $$`

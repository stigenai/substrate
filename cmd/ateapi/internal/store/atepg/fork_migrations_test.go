// Copyright 2026 The Agent Substrate Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package atepg

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/google/go-cmp/cmp"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

// The rehearsal of the move to upstream v1.2. Upstream's migration 000005 has
// the number of the fork's supervisor_termination migration. The fork migration
// moves to its own ledger and runs before the upstream migrations.
const (
	forkMigrationTableName = "fork_schema_migrations"
	forkMigrationFile      = "900001_supervisor_termination.sql"
	upstreamMigration5     = "000005_external_volume_reference_policies.sql"
)

var policyObjects = []string{
	"external_volume_reference_policies",
	"external_volume_atespace_grants",
	"external_volume_all_atespace_grants",
	"external_volume_atespace_grants_policy_idx",
}

func readMigration(t *testing.T, fsys fs.FS, name string) *fstest.MapFile {
	t.Helper()
	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	return &fstest.MapFile{Data: data}
}

// legacyMigrations is the migration set of v1.1.0-stigenai.2.
func legacyMigrations(t *testing.T) fstest.MapFS {
	t.Helper()
	files := fstest.MapFS{}
	for _, name := range []string{
		"000001_initial.sql",
		"000002_csi_drivers.sql",
		"000003_external_volumes.sql",
		"000004_external_volume_classes.sql",
		"000005_supervisor_termination.sql",
	} {
		files[name] = readMigration(t, migrationFiles, "migrations/"+name)
	}
	return files
}

// upstreamMigrations is the migration set that v1.2 takes from upstream.
func upstreamMigrations(t *testing.T) fstest.MapFS {
	t.Helper()
	files := legacyMigrations(t)
	delete(files, "000005_supervisor_termination.sql")
	files[upstreamMigration5] = readMigration(t, os.DirFS("testdata"), upstreamMigration5)
	return files
}

// migrateUpTo applies files through version to the upstream ledger.
func migrateUpTo(t *testing.T, pool *pgxpool.Pool, files fs.FS, version int64) {
	t.Helper()
	provider, err := openMigrationProvider(t.Context(), pool, files)
	if err != nil {
		t.Fatalf("open migration provider: %v", err)
	}
	_, upErr := provider.UpTo(t.Context(), version)
	if err := errors.Join(upErr, provider.Close()); err != nil {
		t.Fatalf("migrate up to %d: %v", version, err)
	}
}

func migrateUpstream(t *testing.T, pool *pgxpool.Pool, files fs.FS) int {
	t.Helper()
	provider, err := openMigrationProvider(t.Context(), pool, files)
	if err != nil {
		t.Fatalf("open upstream migration provider: %v", err)
	}
	results, upErr := provider.Up(t.Context())
	if err := errors.Join(upErr, provider.Close()); err != nil {
		t.Fatalf("apply upstream migrations: %v", err)
	}
	return len(results)
}

// migrateFork applies files to the fork ledger under the lock that the
// upstream migrations use.
func migrateFork(ctx context.Context, pool *pgxpool.Pool, files fs.FS) (int, error) {
	lockID, err := migrationLockID(ctx, pool)
	if err != nil {
		return 0, err
	}
	locker, err := lock.NewPostgresSessionLocker(lock.WithLockID(lockID), lock.WithLockTimeout(1, 300))
	if err != nil {
		return 0, err
	}
	db := stdlib.OpenDBFromPool(pool)
	provider, err := goose.NewProvider(goose.DialectPostgres, db, files,
		goose.WithTableName(forkMigrationTableName), goose.WithSessionLocker(locker))
	if err != nil {
		return 0, errors.Join(err, db.Close())
	}
	results, upErr := provider.Up(ctx)
	return len(results), errors.Join(upErr, provider.Close())
}

func stagedForkMigrations() fs.FS { return os.DirFS("fork_migrations") }

// upgrade runs the fork migration and then the upstream migrations. It returns
// the number of migrations that each ledger applied.
func upgrade(t *testing.T, pool *pgxpool.Pool) (forkApplied, upstreamApplied int) {
	t.Helper()
	forkApplied, err := migrateFork(t.Context(), pool, stagedForkMigrations())
	if err != nil {
		t.Fatalf("apply fork migrations: %v", err)
	}
	return forkApplied, migrateUpstream(t, pool, upstreamMigrations(t))
}

// newMigrationSchema returns a pool on a new empty schema.
func newMigrationSchema(t *testing.T, schema string) *pgxpool.Pool {
	t.Helper()
	admin := requirePool(t)
	quoted := pgx.Identifier{schema}.Sanitize()
	drop := "DROP SCHEMA IF EXISTS " + quoted + " CASCADE"
	mustExec(t, admin, drop+"; CREATE SCHEMA "+quoted)
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), drop); err != nil {
			t.Errorf("drop schema %s: %v", schema, err)
		}
	})
	pool, err := pgxpool.New(t.Context(), containerDSN+"&search_path="+schema)
	if err != nil {
		t.Fatalf("open migration pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), sql); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

// queryStrings returns the one text column of a query.
func queryStrings(t *testing.T, pool *pgxpool.Pool, sql string) []string {
	t.Helper()
	rows, err := pool.Query(t.Context(), sql)
	if err != nil {
		t.Fatalf("query %q: %v", sql, err)
	}
	values, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("query %q: %v", sql, err)
	}
	return values
}

func relationExists(t *testing.T, pool *pgxpool.Pool, name string) bool {
	t.Helper()
	var exists bool
	if err := pool.QueryRow(t.Context(),
		"SELECT to_regclass(quote_ident(current_schema()) || '.' || $1) IS NOT NULL", name).Scan(&exists); err != nil {
		t.Fatalf("find relation %s: %v", name, err)
	}
	return exists
}

// ledger returns the rows of a migration ledger, or nil if it does not exist.
func ledger(t *testing.T, pool *pgxpool.Pool, table string) []string {
	t.Helper()
	if !relationExists(t, pool, table) {
		return nil
	}
	return queryStrings(t, pool, "SELECT version_id || ' ' || is_applied FROM "+table+" ORDER BY version_id, id")
}

func appliedRows(versions ...string) []string {
	rows := []string{"0 true"}
	for _, v := range versions {
		rows = append(rows, v+" true")
	}
	return rows
}

const (
	insertReceipt = "INSERT INTO supervisor_terminations (atespace, actor_name, actor_uid, activation_id, proto) VALUES ('space', 'actor', 'uid', 'activation', '\\x00ff10')"
	receiptRows   = "SELECT concat_ws(' ', atespace, actor_name, actor_uid, activation_id, encode(proto, 'hex')) FROM supervisor_terminations ORDER BY activation_id"
	knownReceipt  = "space actor uid activation 00ff10"
)

// newLegacySchema returns a v1.1.0-stigenai.2 database with one receipt.
func newLegacySchema(t *testing.T, schema string) *pgxpool.Pool {
	t.Helper()
	pool := newMigrationSchema(t, schema)
	migrateUpTo(t, pool, legacyMigrations(t), 5)
	mustExec(t, pool, insertReceipt)
	return pool
}

func checkUpgraded(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if diff := cmp.Diff(appliedRows("1", "2", "3", "4", "5"), ledger(t, pool, migrationTableName)); diff != "" {
		t.Errorf("upstream ledger (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(appliedRows("900001"), ledger(t, pool, forkMigrationTableName)); diff != "" {
		t.Errorf("fork ledger (-want +got):\n%s", diff)
	}
	for _, name := range policyObjects {
		if !relationExists(t, pool, name) {
			t.Errorf("%s is missing", name)
		}
	}
}

// checkReceiptProtections proves that new receipts work and stay immutable.
func checkReceiptProtections(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	mustExec(t, pool, "INSERT INTO supervisor_terminations (atespace, actor_name, actor_uid, activation_id, proto) VALUES ('space', 'actor', 'uid', 'next', '\\x01')")
	for _, tc := range []struct{ sql, code, message string }{
		{"INSERT INTO supervisor_terminations (atespace, actor_name, actor_uid, activation_id, proto) VALUES ('space', 'actor', 'uid', 'next', '\\x02')", "23505", "duplicate key"},
		{"UPDATE supervisor_terminations SET proto = '\\x02'", "P0001", "supervisor termination receipts are immutable"},
		{"DELETE FROM supervisor_terminations", "P0001", "supervisor termination receipts are immutable"},
		{"TRUNCATE supervisor_terminations", "P0001", "supervisor termination receipts are immutable"},
	} {
		_, err := pool.Exec(t.Context(), tc.sql)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != tc.code || !strings.Contains(pgErr.Message, tc.message) {
			t.Errorf("%s: error = %v, want %s %q", tc.sql, err, tc.code, tc.message)
		}
	}
}

func TestForkMigrationUpgrade(t *testing.T) {
	t.Run("legacy", testForkMigrationLegacy)
	t.Run("clean", testForkMigrationClean)
	t.Run("rejected", testForkMigrationRejected)
}

func testForkMigrationLegacy(t *testing.T) {
	// Without the repair, Goose reads version 5 as applied and skips upstream's.
	skipped := newLegacySchema(t, "fork-upgrade-skipped")
	if applied := migrateUpstream(t, skipped, upstreamMigrations(t)); applied != 0 {
		t.Fatalf("upstream migrations applied without repair = %d, want 0", applied)
	}
	for _, name := range policyObjects {
		if relationExists(t, skipped, name) {
			t.Fatalf("%s exists without repair", name)
		}
	}

	neighbor := newLegacySchema(t, "fork-upgrade-neighbor")
	pool := newLegacySchema(t, "fork-upgrade-legacy")
	if applied, err := migrateFork(t.Context(), pool, stagedForkMigrations()); err != nil || applied != 1 {
		t.Errorf("fork migrations = %d, %v, want 1 applied", applied, err)
	} else if diff := cmp.Diff(appliedRows("1", "2", "3", "4"), ledger(t, pool, migrationTableName)); diff != "" {
		t.Errorf("upstream ledger after the fork migration (-want +got):\n%s", diff)
	}
	// A restart at this boundary completes the upgrade.
	if forkApplied, upstreamApplied := upgrade(t, pool); forkApplied != 0 || upstreamApplied != 1 {
		t.Errorf("applied after restart = %d fork, %d upstream, want 0 and 1", forkApplied, upstreamApplied)
	}
	checkUpgraded(t, pool)
	if diff := cmp.Diff([]string{knownReceipt}, queryStrings(t, pool, receiptRows)); diff != "" {
		t.Errorf("receipts (-want +got):\n%s", diff)
	}
	checkReceiptProtections(t, pool)
	if forkApplied, upstreamApplied := upgrade(t, pool); forkApplied != 0 || upstreamApplied != 0 {
		t.Errorf("second run applied %d fork, %d upstream, want none", forkApplied, upstreamApplied)
	}

	// The fork migration accepts the intact objects of a completed upgrade.
	receipts := queryStrings(t, pool, receiptRows)
	mustExec(t, pool, "DROP TABLE "+forkMigrationTableName)
	if forkApplied, upstreamApplied := upgrade(t, pool); forkApplied != 1 || upstreamApplied != 0 {
		t.Errorf("replay applied %d fork, %d upstream, want 1 and 0", forkApplied, upstreamApplied)
	}
	checkUpgraded(t, pool)
	if diff := cmp.Diff(receipts, queryStrings(t, pool, receiptRows)); diff != "" {
		t.Errorf("receipts after replay (-want +got):\n%s", diff)
	}

	next := upstreamMigrations(t)
	next["000006_next.sql"] = &fstest.MapFile{Data: []byte("-- +goose Up\nCREATE TABLE next_upstream (id integer);")}
	if applied := migrateUpstream(t, pool, next); applied != 1 {
		t.Errorf("upstream migration 6 applied %d times, want 1", applied)
	}

	if diff := cmp.Diff(appliedRows("1", "2", "3", "4", "5"), ledger(t, neighbor, migrationTableName)); diff != "" {
		t.Errorf("neighbor ledger (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{knownReceipt}, queryStrings(t, neighbor, receiptRows)); diff != "" {
		t.Errorf("neighbor receipts (-want +got):\n%s", diff)
	}
}

const insertPolicy = `
	INSERT INTO atespaces (name, uid, version, proto) VALUES ('space', 'u', 1, '');
	INSERT INTO external_volumes (atespace, name, uid, version, proto) VALUES ('space', 'volume', 'u', 1, '');
	INSERT INTO external_volume_reference_policies (atespace, volume_name, uid, version, proto) VALUES ('space', 'volume', 'u', 1, '\\x01');
	INSERT INTO external_volume_atespace_grants (atespace, volume_atespace, volume_name) VALUES ('other', 'space', 'volume');
	INSERT INTO external_volume_all_atespace_grants (volume_atespace, volume_name) VALUES ('space', 'volume')`

const policyRows = `
	SELECT concat_ws(' ', atespace, volume_name, uid, version, encode(proto, 'hex')) FROM external_volume_reference_policies
	UNION ALL SELECT concat_ws(' ', atespace, volume_atespace, volume_name) FROM external_volume_atespace_grants
	UNION ALL SELECT concat_ws(' ', volume_atespace, volume_name) FROM external_volume_all_atespace_grants`

// testForkMigrationClean covers the databases that never ran the fork.
func testForkMigrationClean(t *testing.T) {
	for name, version := range map[string]int64{"empty": 0, "1": 1, "2": 2, "3": 3, "4": 4, "5": 5} {
		t.Run(name, func(t *testing.T) {
			pool := newMigrationSchema(t, "fork-upgrade-upstream-"+name)
			if version > 0 {
				migrateUpTo(t, pool, upstreamMigrations(t), version)
			}
			var policies []string
			if version == 5 {
				mustExec(t, pool, insertPolicy)
				policies = queryStrings(t, pool, policyRows)
			}
			if forkApplied, upstreamApplied := upgrade(t, pool); forkApplied != 1 || upstreamApplied != int(5-version) {
				t.Errorf("applied %d fork, %d upstream, want 1 and %d", forkApplied, upstreamApplied, 5-version)
			}
			checkUpgraded(t, pool)
			if version == 5 {
				if diff := cmp.Diff(policies, queryStrings(t, pool, policyRows)); diff != "" {
					t.Errorf("policy data (-want +got):\n%s", diff)
				}
			}
			mustExec(t, pool, insertReceipt)
			checkReceiptProtections(t, pool)
			if forkApplied, upstreamApplied := upgrade(t, pool); forkApplied != 0 || upstreamApplied != 0 {
				t.Errorf("second run applied %d fork, %d upstream, want none", forkApplied, upstreamApplied)
			}
		})
	}
}

// databaseState is all that a rejected fork migration must leave unchanged.
func databaseState(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	state := ledger(t, pool, migrationTableName)
	state = append(state, queryStrings(t, pool, `
		SELECT c.relname || ' ' || c.relkind::text || c.relpersistence::text FROM pg_class c
		WHERE c.relnamespace = quote_ident(current_schema())::regnamespace
		AND c.relname NOT LIKE 'fork_schema_migrations%'
		UNION ALL SELECT proname || prosrc FROM pg_proc WHERE pronamespace = quote_ident(current_schema())::regnamespace
		UNION ALL SELECT pg_get_triggerdef(t.oid) || t.tgenabled::text FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid
		WHERE c.relnamespace = quote_ident(current_schema())::regnamespace AND NOT t.tgisinternal
		ORDER BY 1`)...)
	if relationExists(t, pool, "supervisor_terminations") {
		state = append(state, queryStrings(t, pool, "SELECT t::text FROM supervisor_terminations t ORDER BY 1")...)
	}
	return state
}

// testForkMigrationRejected covers states that the fork migration must not
// change.
func testForkMigrationRejected(t *testing.T) {
	// Each case changes a copy of a database: a legacy one, or upstream
	// migrations 1 to upstream.
	const noPolicy = -1
	for name, tc := range map[string]struct {
		upstream int64
		change   string
	}{
		"duplicate 5":                {noPolicy, "INSERT INTO schema_migrations (version_id, is_applied) VALUES (5, true)"},
		"5 not applied":              {noPolicy, "UPDATE schema_migrations SET is_applied = false WHERE version_id = 5"},
		"5 absent":                   {noPolicy, "DELETE FROM schema_migrations WHERE version_id = 5"},
		"duplicate 2":                {noPolicy, "INSERT INTO schema_migrations (version_id, is_applied) VALUES (2, true)"},
		"gap":                        {noPolicy, "DELETE FROM schema_migrations WHERE version_id = 3"},
		"duplicate for gap":          {noPolicy, "UPDATE schema_migrations SET version_id = 2 WHERE version_id = 3"},
		"no baseline":                {noPolicy, "DELETE FROM schema_migrations WHERE version_id = 0"},
		"empty ledger":               {noPolicy, "DELETE FROM schema_migrations"},
		"version 6":                  {noPolicy, "INSERT INTO schema_migrations (version_id, is_applied) VALUES (6, true)"},
		"version 6 without receipts": {4, "INSERT INTO schema_migrations (version_id, is_applied) VALUES (5, true), (6, true)"},
		"negative version":           {noPolicy, "UPDATE schema_migrations SET version_id = -1 WHERE version_id = 0"},
		"conditional trigger": {noPolicy, `CREATE OR REPLACE TRIGGER supervisor_termination_immutable BEFORE UPDATE OR DELETE ON supervisor_terminations
			FOR EACH ROW WHEN (false) EXECUTE FUNCTION reject_supervisor_termination_mutation()`},
		"column list trigger": {noPolicy, `CREATE OR REPLACE TRIGGER supervisor_termination_immutable BEFORE UPDATE OF atespace OR DELETE ON supervisor_terminations
			FOR EACH ROW EXECUTE FUNCTION reject_supervisor_termination_mutation()`},
		"wrong key":       {noPolicy, "ALTER TABLE supervisor_terminations DROP CONSTRAINT supervisor_terminations_pkey, ADD PRIMARY KEY (atespace, actor_name)"},
		"no key":          {noPolicy, "ALTER TABLE supervisor_terminations DROP CONSTRAINT supervisor_terminations_pkey"},
		"nullable column": {noPolicy, "ALTER TABLE supervisor_terminations ALTER COLUMN proto DROP NOT NULL"},
		"extra column":    {noPolicy, "ALTER TABLE supervisor_terminations ADD COLUMN extra text"},
		"dropped column":  {noPolicy, "ALTER TABLE supervisor_terminations ADD COLUMN extra text; ALTER TABLE supervisor_terminations DROP COLUMN extra"},
		"column type":     {noPolicy, "ALTER TABLE supervisor_terminations ALTER COLUMN atespace TYPE varchar"},
		"key on another table": {noPolicy, `CREATE TABLE other (LIKE supervisor_terminations INCLUDING ALL);
			ALTER TABLE supervisor_terminations DROP CONSTRAINT supervisor_terminations_pkey`},
		"trigger on another table": {noPolicy, `CREATE TABLE other (id integer);
			DROP TRIGGER supervisor_termination_immutable ON supervisor_terminations;
			CREATE TRIGGER supervisor_termination_immutable BEFORE UPDATE OR DELETE ON other
			FOR EACH ROW EXECUTE FUNCTION reject_supervisor_termination_mutation()`},
		"renamed trigger":  {noPolicy, "ALTER TRIGGER supervisor_termination_immutable ON supervisor_terminations RENAME TO other"},
		"no trigger":       {noPolicy, "DROP TRIGGER supervisor_termination_immutable ON supervisor_terminations"},
		"disabled trigger": {noPolicy, "ALTER TABLE supervisor_terminations DISABLE TRIGGER supervisor_termination_immutable"},
		"update-only trigger": {noPolicy, `CREATE OR REPLACE TRIGGER supervisor_termination_immutable BEFORE UPDATE ON supervisor_terminations
			FOR EACH ROW EXECUTE FUNCTION reject_supervisor_termination_mutation()`},
		"other function": {noPolicy, `CREATE FUNCTION other() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END;';
			CREATE OR REPLACE TRIGGER supervisor_termination_immutable BEFORE UPDATE OR DELETE ON supervisor_terminations
			FOR EACH ROW EXECUTE FUNCTION other()`},
		"permissive function": {noPolicy, `CREATE OR REPLACE FUNCTION reject_supervisor_termination_mutation() RETURNS trigger
			LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END;'`},
		"no receipt objects": {noPolicy, "DROP TABLE supervisor_terminations; DROP FUNCTION reject_supervisor_termination_mutation()"},
		"function only":      {noPolicy, "DROP TABLE supervisor_terminations"},
		"unlogged receipts":  {noPolicy, "ALTER TABLE supervisor_terminations SET UNLOGGED"},
		"partitioned receipts": {noPolicy, `DROP TABLE supervisor_terminations;
			CREATE TABLE supervisor_terminations (atespace text NOT NULL, actor_name text NOT NULL, actor_uid text NOT NULL,
				activation_id text NOT NULL, proto bytea NOT NULL,
				PRIMARY KEY (atespace, actor_name, actor_uid, activation_id)) PARTITION BY LIST (atespace);
			CREATE TRIGGER supervisor_termination_immutable BEFORE UPDATE OR DELETE ON supervisor_terminations
				FOR EACH ROW EXECUTE FUNCTION reject_supervisor_termination_mutation()`},
		"unlogged policy table": {5, "ALTER TABLE external_volume_all_atespace_grants SET UNLOGGED"},
		"view for policy table": {5, `DROP TABLE external_volume_all_atespace_grants;
			CREATE VIEW external_volume_all_atespace_grants AS SELECT 1 AS id`},
		"table for policy index": {5, `DROP INDEX external_volume_atespace_grants_policy_idx;
			CREATE TABLE external_volume_atespace_grants_policy_idx (id integer);
			CREATE INDEX other ON external_volume_atespace_grants (volume_atespace, volume_name)`},
		"policy index on another table": {5, `DROP INDEX external_volume_atespace_grants_policy_idx;
			CREATE INDEX external_volume_atespace_grants_policy_idx
			ON external_volume_all_atespace_grants (volume_atespace, volume_name)`},
		"policy index with other keys": {5, `DROP INDEX external_volume_atespace_grants_policy_idx;
			CREATE INDEX external_volume_atespace_grants_policy_idx
			ON external_volume_atespace_grants (volume_name, volume_atespace)`},
		"unique policy index": {5, `DROP INDEX external_volume_atespace_grants_policy_idx;
			CREATE UNIQUE INDEX external_volume_atespace_grants_policy_idx
			ON external_volume_atespace_grants (volume_atespace, volume_name)`},
		"invalid policy index": {5, `UPDATE pg_index SET indisvalid = false
			WHERE indexrelid = 'external_volume_atespace_grants_policy_idx'::regclass`},
		"legacy with wrong policy objects": {noPolicy, `CREATE VIEW external_volume_reference_policies AS SELECT 1 AS id;
			CREATE VIEW external_volume_atespace_grants AS SELECT 1 AS id;
			CREATE VIEW external_volume_all_atespace_grants AS SELECT 1 AS id;
			CREATE VIEW external_volume_atespace_grants_policy_idx AS SELECT 1 AS id`},
		"one policy table":      {noPolicy, "CREATE TABLE external_volume_reference_policies (id integer)"},
		"only the grants table": {noPolicy, "CREATE TABLE external_volume_atespace_grants (id integer)"},
		"only the grants index": {noPolicy, "CREATE TABLE external_volume_atespace_grants_policy_idx (id integer)"},
		"incomplete policy set": {5, "DROP INDEX external_volume_atespace_grants_policy_idx"},
		"upstream 5 without policy set": {5, `DROP TABLE external_volume_atespace_grants, external_volume_all_atespace_grants,
			external_volume_reference_policies`},
		"bad receipts after upstream 5": {5, "CREATE TABLE supervisor_terminations (id integer)"},
		"policy table before 5":         {4, "CREATE TABLE external_volume_all_atespace_grants (id integer)"},
		"receipts before 5":             {4, string(readMigration(t, migrationFiles, "migrations/000005_supervisor_termination.sql").Data)},
		"function before 5": {4, `CREATE FUNCTION reject_supervisor_termination_mutation() RETURNS trigger
			LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END;'`},
	} {
		t.Run(name, func(t *testing.T) {
			schema := "fork-upgrade-rejected-" + strings.ReplaceAll(name, " ", "-")
			var pool *pgxpool.Pool
			if tc.upstream == noPolicy {
				pool = newLegacySchema(t, schema)
			} else {
				pool = newMigrationSchema(t, schema)
				migrateUpTo(t, pool, upstreamMigrations(t), tc.upstream)
			}
			mustExec(t, pool, tc.change)
			checkForkRejects(t, pool, stagedForkMigrations(), "fork migration 900001: unexpected schema state")
		})
	}

	// A failure after the delete of the legacy row rolls the delete back.
	t.Run("failure after delete", func(t *testing.T) {
		pool := newLegacySchema(t, "fork-upgrade-rollback")
		file := readMigration(t, stagedForkMigrations(), forkMigrationFile)
		files := fstest.MapFS{forkMigrationFile: {Data: append(slices.Clone(file.Data),
			"\n-- +goose StatementBegin\nDO $$ BEGIN IF EXISTS (SELECT 1 FROM schema_migrations WHERE version_id = 5) THEN RAISE 'row 5 not deleted'; END IF; RAISE 'injected failure'; END $$;\n-- +goose StatementEnd\n"...)}}
		checkForkRejects(t, pool, files, "injected failure")
	})
}

func checkForkRejects(t *testing.T, pool *pgxpool.Pool, files fs.FS, message string) {
	t.Helper()
	before := databaseState(t, pool)
	_, err := migrateFork(t.Context(), pool, files)
	if err == nil || !strings.Contains(err.Error(), message) {
		t.Fatalf("fork migration error = %v, want %q", err, message)
	}
	if diff := cmp.Diff(before, databaseState(t, pool)); diff != "" {
		t.Errorf("database changed (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(appliedRows(), ledger(t, pool, forkMigrationTableName)); diff != "" {
		t.Errorf("fork ledger (-want +got):\n%s", diff)
	}
}

// Package migrate applies the PostgreSQL migrations in db/NNN_*.sql.
//
// Postgres runs /docker-entrypoint-initdb.d scripts only when its data
// directory is empty, so before this runner an upgrade never reached an
// existing database. The runner records each applied file in
// schema_migrations and applies the rest in name order, one transaction per
// file, under an advisory lock so concurrent API replicas wait for each other.
//
// A database created before schema_migrations existed is adopted: an
// unrecorded early file whose objects are already there (legacyMarkers) is
// recorded without running, because most early files are not safe to run
// twice.
package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// advisoryLockKey serializes runners across API replicas ("dataflow" in hex).
const advisoryLockKey int64 = 0x64617461666c6f77

var fileName = regexp.MustCompile(`^[0-9]{3}_[a-z0-9_]+\.sql$`)

// Migration is one db/NNN_name.sql file. Version is the file name without
// ".sql": two files share the 019 prefix, so the number alone is not unique.
type Migration struct {
	Version  string
	SQL      string
	Checksum string
}

// Load reads the migration files in dir, sorted by name.
func Load(dir string) ([]Migration, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var migrations []Migration
	for _, entry := range entries {
		if entry.IsDir() || !fileName.MatchString(entry.Name()) {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(body)
		migrations = append(migrations, Migration{
			Version:  strings.TrimSuffix(entry.Name(), ".sql"),
			SQL:      string(body),
			Checksum: hex.EncodeToString(sum[:]),
		})
	}
	if len(migrations) == 0 {
		return nil, fmt.Errorf("no migrations found in %s", dir)
	}
	sort.Slice(migrations, func(i, j int) bool { return migrations[i].Version < migrations[j].Version })
	return migrations, nil
}

// Apply brings the database up to date and returns the versions it ran.
// conn must belong to the role that owns the schema (DATABASE_URL), not the
// RLS-bound application role.
func Apply(ctx context.Context, conn *pgx.Conn, migrations []Migration) ([]string, error) {
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, advisoryLockKey); err != nil {
		return nil, fmt.Errorf("lock migrations: %w", err)
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, advisoryLockKey)
	}()

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS public.schema_migrations (
  version    TEXT PRIMARY KEY,
  checksum   TEXT NOT NULL,
  applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
)`); err != nil {
		return nil, fmt.Errorf("create schema_migrations: %w", err)
	}
	applied, err := appliedVersions(ctx, conn)
	if err != nil {
		return nil, err
	}

	var ran []string
	for _, migration := range migrations {
		if checksum, ok := applied[migration.Version]; ok {
			if checksum != migration.Checksum {
				slog.Warn("applied migration file has changed since it ran; edits to applied files are not re-run", "version", migration.Version)
			}
			continue
		}
		// Checked on every run, not only the first, so an adoption that was
		// interrupted part-way resumes instead of re-running early files.
		present, err := legacyApplied(ctx, conn, migration.Version)
		if err != nil {
			return ran, fmt.Errorf("inspect %s: %w", migration.Version, err)
		}
		if present {
			if err := record(ctx, conn, migration); err != nil {
				return ran, err
			}
			slog.Info("recorded migration already present in the database", "version", migration.Version)
			continue
		}
		if err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, migration.SQL); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO public.schema_migrations (version, checksum) VALUES ($1, $2)`, migration.Version, migration.Checksum)
			return err
		}); err != nil {
			return ran, fmt.Errorf("apply migration %s: %w", migration.Version, err)
		}
		slog.Info("applied migration", "version", migration.Version)
		ran = append(ran, migration.Version)
	}
	return ran, nil
}

// Pending lists the migrations the database has not recorded.
func Pending(ctx context.Context, conn *pgx.Conn, migrations []Migration) ([]string, error) {
	var tracked bool
	if err := conn.QueryRow(ctx, `SELECT to_regclass('public.schema_migrations') IS NOT NULL`).Scan(&tracked); err != nil {
		return nil, fmt.Errorf("check schema_migrations: %w", err)
	}
	applied := map[string]string{}
	if tracked {
		var err error
		if applied, err = appliedVersions(ctx, conn); err != nil {
			return nil, err
		}
	}
	var pending []string
	for _, migration := range migrations {
		if _, ok := applied[migration.Version]; !ok {
			pending = append(pending, migration.Version)
		}
	}
	return pending, nil
}

func appliedVersions(ctx context.Context, conn *pgx.Conn) (map[string]string, error) {
	rows, err := conn.Query(ctx, `SELECT version, checksum FROM public.schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("read schema_migrations: %w", err)
	}
	applied := map[string]string{}
	for rows.Next() {
		var version, checksum string
		if err := rows.Scan(&version, &checksum); err != nil {
			return nil, err
		}
		applied[version] = checksum
	}
	return applied, rows.Err()
}

func record(ctx context.Context, conn *pgx.Conn, migration Migration) error {
	if _, err := conn.Exec(ctx, `INSERT INTO public.schema_migrations (version, checksum) VALUES ($1, $2) ON CONFLICT (version) DO NOTHING`, migration.Version, migration.Checksum); err != nil {
		return fmt.Errorf("record migration %s: %w", migration.Version, err)
	}
	return nil
}

// legacyMarkers tell whether a database created before schema_migrations
// already has a file's effect: each query checks an object the file creates
// (or what a later file replaced it with). A true marker records the file
// without running it; a false one runs it.
// Files added after the runner need no marker; it records them as they run.
var legacyMarkers = map[string]string{
	"001_init": tableExists("pipelines"),
	"002_auth": tableExists("tenants"),
	"003_rls":  `SELECT COALESCE((SELECT relrowsecurity FROM pg_class WHERE oid = to_regclass('public.pipelines')), false)`,
	// 010 drops oauth_connections in favour of connector_instances.
	"004_oauth":                       `SELECT to_regclass('public.oauth_connections') IS NOT NULL OR to_regclass('public.connector_instances') IS NOT NULL`,
	"005_billing":                     tableExists("billing_plans"),
	"006_dashboards":                  tableExists("dashboards"),
	"007_kms":                         tableExists("user_key_shares"),
	"008_environments":                columnExists("pipelines", "environment"),
	"009_temporal_execution_identity": columnExists("executions", "workflow_id"),
	"010_connector_instances":         tableExists("connector_instances"),
	"011_pipeline_alerts":             tableExists("pipeline_alerts"),
	"012_execution_retries":           columnExists("executions", "retry_of"),
	"013_asset_materializations":      tableExists("asset_materializations"),
	"014_data_quality":                tableExists("data_quality_results"),
	"015_openlineage":                 tableExists("external_lineage_events"),
	"016_backfills":                   tableExists("backfill_jobs"),
	"017_pipeline_rbac":               tableExists("pipeline_access"),
	"018_oidc_sub":                    columnExists("users", "oidc_sub"),
	"019_feature_entitlements":        tableExists("tenant_feature_entitlements"),
	// A no-op since 002 creates the column; never mounted by docker-compose.
	"019_password_auth":          columnExists("users", "password_hash"),
	"020_cross_run_dedupe":       tableExists("dedupe_keys"),
	"021_engine_entitlements":    `SELECT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'tenant_feature_entitlements_feature_check' AND pg_get_constraintdef(oid) LIKE '%sparkSql%')`,
	"022_flink_execution_state":  columnExists("executions", "cohestra_id"),
	"023_lineage_payload":        columnExists("external_lineage_events", "payload"),
	"024_pipeline_list_indexes":  `SELECT to_regclass('public.idx_pipelines_tenant_created_id') IS NOT NULL`,
	"025_retention_function":     functionExists("purge_aged_data"),
	"026_runtime_lineage":        columnExists("executions", "trace_id"),
	"027_execution_controls":     columnExists("executions", "control_state"),
	"028_public_entry_resolvers": functionExists("claim_email_invitation"),
	"029_password_resets":        tableExists("password_resets"),
}

func tableExists(name string) string {
	return fmt.Sprintf(`SELECT to_regclass('public.%s') IS NOT NULL`, name)
}

func columnExists(table, column string) string {
	return fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = 'public' AND table_name = '%s' AND column_name = '%s')`, table, column)
}

func functionExists(name string) string {
	return fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = 'public' AND p.proname = '%s')`, name)
}

func legacyApplied(ctx context.Context, conn *pgx.Conn, version string) (bool, error) {
	query, ok := legacyMarkers[version]
	if !ok {
		// Added after the runner: a database without schema_migrations
		// cannot have it yet.
		return false, nil
	}
	var present bool
	err := conn.QueryRow(ctx, query).Scan(&present)
	return present, err
}

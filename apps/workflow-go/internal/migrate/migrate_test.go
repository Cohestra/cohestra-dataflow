package migrate

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

const repoMigrations = "../../../../db"

// lastPreRunnerVersion is the newest file that existed before the runner;
// every file up to it needs a legacy marker, later files must not have one.
const lastPreRunnerVersion = "029_password_resets"

func loadRepoMigrations(t *testing.T) []Migration {
	t.Helper()
	migrations, err := Load(repoMigrations)
	if err != nil {
		t.Fatal(err)
	}
	return migrations
}

func TestLegacyMarkersCoverEveryPreRunnerFile(t *testing.T) {
	migrations := loadRepoMigrations(t)
	versions := map[string]bool{}
	for _, migration := range migrations {
		versions[migration.Version] = true
		_, hasMarker := legacyMarkers[migration.Version]
		if migration.Version <= lastPreRunnerVersion && !hasMarker {
			t.Errorf("%s predates the runner but has no legacy marker", migration.Version)
		}
		if migration.Version > lastPreRunnerVersion && hasMarker {
			t.Errorf("%s is recorded by the runner and must not have a legacy marker", migration.Version)
		}
	}
	for version := range legacyMarkers {
		if !versions[version] {
			t.Errorf("legacy marker %s names no migration file", version)
		}
	}
}

func TestLoadSkipsNonMigrationFiles(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"002_b.sql":        "SELECT 2;",
		"001_a.sql":        "SELECT 1;",
		"README.md":        "not sql",
		"init.sql":         "no number",
		"003_c.sql.orig":   "backup",
		"clickhouse/x.sql": "",
	} {
		if name == "clickhouse/x.sql" {
			if err := os.Mkdir(dir+"/clickhouse", 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(dir+"/"+name, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	migrations, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, migration := range migrations {
		got = append(got, migration.Version)
	}
	if want := []string{"001_a", "002_b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Load = %v, want %v", got, want)
	}
	if _, err := Load(t.TempDir()); err == nil {
		t.Fatal("Load of an empty directory must fail")
	}
}

// scratchDatabase creates an empty database on the server named by
// MIGRATION_TEST_DATABASE_URL (a role allowed to CREATE DATABASE) and drops
// it when the test ends.
func scratchDatabase(t *testing.T) string {
	t.Helper()
	admin := os.Getenv("MIGRATION_TEST_DATABASE_URL")
	if admin == "" {
		t.Skip("MIGRATION_TEST_DATABASE_URL must name a PostgreSQL server where the role may create databases")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	name := fmt.Sprintf("migrate_test_%d", time.Now().UnixNano())
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn, err := pgx.Connect(context.Background(), admin)
		if err != nil {
			return
		}
		defer conn.Close(context.Background())
		_, _ = conn.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	})
	parsed, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	parsed.Path = "/" + name
	return parsed.String()
}

func connect(t *testing.T, dsn string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn
}

func markerPresent(t *testing.T, conn *pgx.Conn, version string) bool {
	t.Helper()
	present, err := legacyApplied(context.Background(), conn, version)
	if err != nil {
		t.Fatalf("marker %s: %v", version, err)
	}
	return present
}

// applyLikeInitdb runs files the way /docker-entrypoint-initdb.d does,
// without recording them: a database created before the runner.
func applyLikeInitdb(t *testing.T, conn *pgx.Conn, migrations []Migration) {
	t.Helper()
	for _, migration := range migrations {
		if _, err := conn.Exec(context.Background(), migration.SQL); err != nil {
			t.Fatalf("initdb %s: %v", migration.Version, err)
		}
	}
}

func recorded(t *testing.T, conn *pgx.Conn) int {
	t.Helper()
	var count int
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// noOpMigrations change nothing on a database built in order, so their
// marker is already true before they run.
var noOpMigrations = map[string]bool{"019_password_auth": true}

// Each marker must be false before its own file runs and true after, or the
// runner would skip a file a database lacks (or re-run one it has).
func TestMigrationsApplyInOrderToAnEmptyDatabase(t *testing.T) {
	migrations := loadRepoMigrations(t)
	conn := connect(t, scratchDatabase(t))
	ctx := context.Background()
	for i, migration := range migrations {
		_, hasMarker := legacyMarkers[migration.Version]
		if hasMarker && !noOpMigrations[migration.Version] && markerPresent(t, conn, migration.Version) {
			t.Fatalf("marker for %s is already true before the file ran", migration.Version)
		}
		ran, err := Apply(ctx, conn, migrations[:i+1])
		if err != nil {
			t.Fatal(err)
		}
		want := []string{migration.Version}
		if noOpMigrations[migration.Version] {
			want = nil
		}
		if !reflect.DeepEqual(ran, want) {
			t.Fatalf("Apply ran %v, want %v", ran, want)
		}
		if hasMarker && !markerPresent(t, conn, migration.Version) {
			t.Fatalf("marker for %s is false after the file ran", migration.Version)
		}
	}
	ran, err := Apply(ctx, conn, migrations)
	if err != nil || len(ran) != 0 {
		t.Fatalf("second Apply ran %v, %v; want nothing", ran, err)
	}
	if pending, err := Pending(ctx, conn, migrations); err != nil || len(pending) != 0 {
		t.Fatalf("Pending = %v, %v", pending, err)
	}
	if got := recorded(t, conn); got != len(migrations) {
		t.Fatalf("schema_migrations has %d rows, want %d", got, len(migrations))
	}
}

// An existing install created through initdb before the newest files existed
// upgrades in place and keeps its data. docker-compose never mounted
// 019_password_auth; it is recorded, not run, since 002 has its column.
func TestMigrationsUpgradeADatabaseCreatedBeforeTheRunner(t *testing.T) {
	migrations := loadRepoMigrations(t)
	conn := connect(t, scratchDatabase(t))
	ctx := context.Background()
	missing := map[string]bool{"019_password_auth": true}
	var want []string
	for _, migration := range migrations[len(migrations)-3:] {
		missing[migration.Version] = true
		want = append(want, migration.Version)
	}
	var existing []Migration
	for _, migration := range migrations {
		if !missing[migration.Version] {
			existing = append(existing, migration)
		}
	}
	applyLikeInitdb(t, conn, existing)
	var tenantID string
	if err := conn.QueryRow(ctx, `INSERT INTO tenants (name) VALUES ('kept') RETURNING id::text`).Scan(&tenantID); err != nil {
		t.Fatal(err)
	}

	pending, err := Pending(ctx, conn, migrations)
	if err != nil || len(pending) != len(migrations) {
		t.Fatalf("Pending before adoption = %v, %v; want every file", pending, err)
	}
	ran, err := Apply(ctx, conn, migrations)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ran, want) {
		t.Fatalf("Apply ran %v, want %v", ran, want)
	}
	if got := recorded(t, conn); got != len(migrations) {
		t.Fatalf("schema_migrations has %d rows, want %d", got, len(migrations))
	}
	var name string
	if err := conn.QueryRow(ctx, `SELECT name FROM tenants WHERE id = $1`, tenantID).Scan(&name); err != nil || name != "kept" {
		t.Fatalf("seeded tenant = %q, %v", name, err)
	}
	for version := range legacyMarkers {
		if !markerPresent(t, conn, version) {
			t.Errorf("after the upgrade the marker for %s is still false", version)
		}
	}
}

// A first run that stopped part-way (some files recorded) must not re-run the
// unrecorded files the database already has. Only files that predate the
// runner were ever mounted into initdb; later ones run for the first time.
func TestMigrationsResumeAnInterruptedAdoption(t *testing.T) {
	migrations := loadRepoMigrations(t)
	conn := connect(t, scratchDatabase(t))
	ctx := context.Background()
	var initdb []Migration
	var want []string
	for _, migration := range migrations {
		if migration.Version <= lastPreRunnerVersion {
			initdb = append(initdb, migration)
		} else {
			want = append(want, migration.Version)
		}
	}
	applyLikeInitdb(t, conn, initdb)
	if _, err := Apply(ctx, conn, migrations[:5]); err != nil {
		t.Fatal(err)
	}
	ran, err := Apply(ctx, conn, migrations)
	if err != nil || !reflect.DeepEqual(ran, want) {
		t.Fatalf("Apply ran %v, %v; want %v", ran, err, want)
	}
	if got := recorded(t, conn); got != len(migrations) {
		t.Fatalf("schema_migrations has %d rows, want %d", got, len(migrations))
	}
}

// API replicas starting together wait on the advisory lock; each file runs once.
func TestConcurrentRunnersApplyEachMigrationOnce(t *testing.T) {
	migrations := loadRepoMigrations(t)
	dsn := scratchDatabase(t)
	conns := []*pgx.Conn{connect(t, dsn), connect(t, dsn), connect(t, dsn)}
	var wg sync.WaitGroup
	results := make([][]string, len(conns))
	errs := make([]error, len(conns))
	for i, conn := range conns {
		wg.Add(1)
		go func(i int, conn *pgx.Conn) {
			defer wg.Done()
			results[i], errs[i] = Apply(context.Background(), conn, migrations)
		}(i, conn)
	}
	wg.Wait()
	seen := map[string]int{}
	for i := range conns {
		if errs[i] != nil {
			t.Fatalf("runner %d: %v", i, errs[i])
		}
		for _, version := range results[i] {
			seen[version]++
		}
	}
	for version, count := range seen {
		if count != 1 {
			t.Errorf("%s ran %d times", version, count)
		}
	}
	if got := recorded(t, conns[0]); got != len(migrations) {
		t.Fatalf("schema_migrations has %d rows, want %d", got, len(migrations))
	}
}

// A failing file rolls back alone and stays pending; earlier files stay applied.
func TestFailedMigrationRollsBackAndStaysPending(t *testing.T) {
	conn := connect(t, scratchDatabase(t))
	ctx := context.Background()
	migrations := []Migration{
		{Version: "900_ok", SQL: "CREATE TABLE ok_table (id int);", Checksum: "a"},
		{Version: "901_bad", SQL: "CREATE TABLE half_table (id int); SELECT missing_column FROM ok_table;", Checksum: "b"},
	}
	ran, err := Apply(ctx, conn, migrations)
	if err == nil {
		t.Fatal("Apply must fail on a broken file")
	}
	if !reflect.DeepEqual(ran, []string{"900_ok"}) {
		t.Fatalf("Apply ran %v before failing", ran)
	}
	var half bool
	if err := conn.QueryRow(ctx, `SELECT to_regclass('public.half_table') IS NOT NULL`).Scan(&half); err != nil || half {
		t.Fatalf("the failed file's first statement was kept (%v, %v)", half, err)
	}
	if pending, err := Pending(ctx, conn, migrations); err != nil || !reflect.DeepEqual(pending, []string{"901_bad"}) {
		t.Fatalf("Pending = %v, %v", pending, err)
	}
}

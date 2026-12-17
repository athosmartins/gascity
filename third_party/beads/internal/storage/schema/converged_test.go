package schema

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func newMockConn(t *testing.T) (*sql.Conn, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New() error = %v", err)
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("db.Conn() error = %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(); _ = db.Close() })
	return conn, mock
}

func expectCurrentDatabase(mock sqlmock.Sqlmock, name any) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT DATABASE()")).
		WillReturnRows(sqlmock.NewRows([]string{"DATABASE()"}).AddRow(name))
}

// expectFastPathMiss walks the pre-lock probe on a database that is one main
// migration behind: the probe declines and the locked path must run unchanged.
func expectFastPathMiss(mock sqlmock.Sqlmock, database string) {
	expectCurrentDatabase(mock, database)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", LatestVersion()-1)
}

func expectNoMigrationWork(mock sqlmock.Sqlmock) {
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", LatestVersion())
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM ignored_schema_migrations", "version", LatestIgnoredVersion())
	expectIgnoredSentinelProbes(mock, true)
	expectContentHashColumnExists(mock)
	expectContentHashColumnExists(mock)
	expectScalar(mock, "SELECT COUNT(*) FROM custom_types", "count", 1)
	expectScalar(mock, "SELECT COUNT(*) FROM custom_statuses", "count", 1)
}

func allIgnorePatterns() []string {
	patterns := append([]string(nil), doltIgnorePatterns...)
	for _, gated := range versionGatedDoltIgnorePatterns {
		patterns = append(patterns, gated.pattern)
	}
	return patterns
}

func expectDoltIgnoreRead(mock sqlmock.Sqlmock, patterns []string) {
	rows := sqlmock.NewRows([]string{"pattern"})
	for _, p := range patterns {
		rows.AddRow(p)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT pattern FROM dolt_ignore")).WillReturnRows(rows)
}

func expectLockFreeProbe(mock sqlmock.Sqlmock, free any) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT IS_FREE_LOCK(?)")).
		WithArgs(MigrationLockName("testdb")).
		WillReturnRows(sqlmock.NewRows([]string{"free"}).AddRow(free))
}

// expectLockTaken proves the locked path was entered: GET_LOCK is issued and
// reports a timeout, which ends the call with ErrMigrationLockUnavailable.
func expectLockTaken(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, ?)")).
		WithArgs(MigrationLockName("testdb"), migrationLockAcquireTimeoutSeconds).
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(0))
}

// assertDeclines proves the probe itself says "not current", and why. sqlmock
// answers an unexpected statement with an error and the probe fails closed, so
// checking only that the lock was taken would also pass for a probe that
// ignored one of its predicates and ran on.
func assertDeclines(t *testing.T, conn *sql.Conn, mock sqlmock.Sqlmock, wantErr error) {
	t.Helper()
	current, err := schemaConfirmedCurrent(context.Background(), conn, "testdb")
	if current || !errors.Is(err, wantErr) {
		t.Fatalf("schemaConfirmedCurrent() = %v, %v, want false, %v", current, err, wantErr)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func assertTookLock(t *testing.T, conn *sql.Conn, mock sqlmock.Sqlmock) {
	t.Helper()
	if _, err := MigrateUpWithLock(context.Background(), conn, "testdb"); !errors.Is(err, ErrMigrationLockUnavailable) {
		t.Fatalf("MigrateUpWithLock() error = %v, want the locked path (ErrMigrationLockUnavailable)", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// A database already at this binary's schema must not take the global lock,
// and must not write (ga-l23lwma: every writable open queued on GET_LOCK).
func TestMigrateUpWithLockSkipsLockWhenSchemaCurrent(t *testing.T) {
	conn, mock := newMockConn(t)
	expectCurrentDatabase(mock, "testdb")
	expectNoMigrationWork(mock)
	expectDoltIgnoreRead(mock, allIgnorePatterns())
	expectLockFreeProbe(mock, 1)

	applied, err := MigrateUpWithLock(context.Background(), conn, "testdb")
	if err != nil || applied != 0 {
		t.Fatalf("MigrateUpWithLock() = %d, %v, want 0, nil", applied, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// With a current schema, a lock that is busy (or whose state the server will
// not tell) is waited for, because a peer may be mid-migration with the cursors
// already at latest. It is then released at once: no no-op pass under it.
func TestMigrateUpWithLockReleasesAtOnceWhenSchemaCurrentAndLockBusy(t *testing.T) {
	for name, free := range map[string]any{"busy": 0, "unknown": nil} {
		t.Run(name, func(t *testing.T) {
			conn, mock := newMockConn(t)
			expectCurrentDatabase(mock, "testdb")
			expectNoMigrationWork(mock)
			expectDoltIgnoreRead(mock, allIgnorePatterns())
			expectLockFreeProbe(mock, free)
			mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, ?)")).
				WithArgs(MigrationLockName("testdb"), migrationLockAcquireTimeoutSeconds).
				WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
			mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
				WithArgs(MigrationLockName("testdb")).
				WillReturnRows(sqlmock.NewRows([]string{"released"}).AddRow(1))

			applied, err := MigrateUpWithLock(context.Background(), conn, "testdb")
			if err != nil || applied != 0 {
				t.Fatalf("MigrateUpWithLock() = %d, %v, want 0, nil", applied, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet SQL expectations: %v", err)
			}
		})
	}
}

// A peer that keeps the lock past the timeout is never ignored.
func TestMigrateUpWithLockTimesOutWhenLockStaysBusy(t *testing.T) {
	conn, mock := newMockConn(t)
	expectCurrentDatabase(mock, "testdb")
	expectNoMigrationWork(mock)
	expectDoltIgnoreRead(mock, allIgnorePatterns())
	expectLockFreeProbe(mock, 0)
	expectLockTaken(mock)
	assertTookLock(t, conn, mock)
}

// Everything short of a positively confirmed current schema takes the lock.
func TestMigrateUpWithLockTakesLockUnlessSchemaConfirmedCurrent(t *testing.T) {
	dbErr := errors.New("boom")
	// Cases whose probe ends in an error rather than a clean "no".
	probeErrors := map[string]error{
		"current database unreadable": dbErr,
		"dolt_ignore unreadable":      dbErr,
	}
	mainVersion := "SELECT COALESCE(MAX(version), 0) FROM schema_migrations"
	ignoredVersion := "SELECT COALESCE(MAX(version), 0) FROM ignored_schema_migrations"

	for name, prime := range map[string]func(sqlmock.Sqlmock){
		"main schema behind": func(m sqlmock.Sqlmock) { expectFastPathMiss(m, "testdb") },
		"fresh database": func(m sqlmock.Sqlmock) {
			expectCurrentDatabase(m, "testdb")
			expectScalar(m, mainVersion, "version", 0)
		},
		"main cursor unreadable": func(m sqlmock.Sqlmock) {
			expectCurrentDatabase(m, "testdb")
			m.ExpectQuery(regexp.QuoteMeta(mainVersion)).WillReturnError(dbErr)
		},
		"ignored schema behind": func(m sqlmock.Sqlmock) {
			expectCurrentDatabase(m, "testdb")
			expectScalar(m, mainVersion, "version", LatestVersion())
			expectScalar(m, ignoredVersion, "version", LatestIgnoredVersion()-1)
			expectIgnoredSentinelProbes(m, true)
		},
		"cursor contradicted by missing wisps table": func(m sqlmock.Sqlmock) {
			expectCurrentDatabase(m, "testdb")
			expectScalar(m, mainVersion, "version", LatestVersion())
			expectScalar(m, ignoredVersion, "version", LatestIgnoredVersion())
			expectScalar(m, "FROM INFORMATION_SCHEMA.TABLES", "count", 0)
		},
		"content_hash column missing": func(m sqlmock.Sqlmock) {
			expectCurrentDatabase(m, "testdb")
			expectScalar(m, mainVersion, "version", LatestVersion())
			expectScalar(m, ignoredVersion, "version", LatestIgnoredVersion())
			expectIgnoredSentinelProbes(m, true)
			m.ExpectQuery(`SHOW COLUMNS FROM schema_migrations LIKE 'content_hash'`).WillReturnRows(showColumnsRows())
		},
		"current database unreadable": func(m sqlmock.Sqlmock) {
			m.ExpectQuery(regexp.QuoteMeta("SELECT DATABASE()")).WillReturnError(dbErr)
		},
		"no database selected": func(m sqlmock.Sqlmock) { expectCurrentDatabase(m, nil) },
		"another database":     func(m sqlmock.Sqlmock) { expectCurrentDatabase(m, "otherdb") },
		"dolt_ignore unreadable": func(m sqlmock.Sqlmock) {
			expectCurrentDatabase(m, "testdb")
			expectNoMigrationWork(m)
			m.ExpectQuery(regexp.QuoteMeta("SELECT pattern FROM dolt_ignore")).WillReturnError(dbErr)
		},
	} {
		t.Run(name, func(t *testing.T) {
			probeConn, probeMock := newMockConn(t)
			prime(probeMock)
			assertDeclines(t, probeConn, probeMock, probeErrors[name])

			conn, mock := newMockConn(t)
			prime(mock)
			expectLockTaken(mock)
			assertTookLock(t, conn, mock)
		})
	}

	for _, missing := range allIgnorePatterns() {
		t.Run("dolt_ignore pattern missing: "+missing, func(t *testing.T) {
			var present []string
			for _, p := range allIgnorePatterns() {
				if p != missing {
					present = append(present, p)
				}
			}
			prime := func(m sqlmock.Sqlmock) {
				expectCurrentDatabase(m, "testdb")
				expectNoMigrationWork(m)
				expectDoltIgnoreRead(m, present)
			}
			probeConn, probeMock := newMockConn(t)
			prime(probeMock)
			assertDeclines(t, probeConn, probeMock, nil)

			conn, mock := newMockConn(t)
			prime(mock)
			expectLockTaken(mock)
			assertTookLock(t, conn, mock)
		})
	}
}

// Fresh-bootstrap heal authority belongs to the init that just created the
// database: its first statement stays GET_LOCK, with no probe before it.
func TestMigrateUpWithLockBootstrapHealSkipsTheProbe(t *testing.T) {
	conn, mock := newMockConn(t)
	expectLockTaken(mock)
	_, err := MigrateUpWithLock(context.Background(), conn, "testdb",
		WithFreshBootstrapHeal(testFreshBootstrapHealCapability(), "tcp:test"))
	if !errors.Is(err, ErrMigrationLockUnavailable) {
		t.Fatalf("MigrateUpWithLock() error = %v, want ErrMigrationLockUnavailable", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// A session on another database must be refused even when that database is
// itself fully current: the unqualified reads would answer for the wrong one.
func TestSchemaConfirmedCurrentRefusesAnotherCurrentDatabase(t *testing.T) {
	conn, mock := newMockConn(t)
	expectCurrentDatabase(mock, "otherdb")
	expectNoMigrationWork(mock)
	expectDoltIgnoreRead(mock, allIgnorePatterns())

	current, err := schemaConfirmedCurrent(context.Background(), conn, "testdb")
	if current || err != nil {
		t.Fatalf("schemaConfirmedCurrent() = %v, %v, want false, nil", current, err)
	}
}

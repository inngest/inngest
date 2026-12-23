package clickhouse

import (
	"context"
	"embed"
	"fmt"
	"io/fs"

	"github.com/inngest/inngest/pkg/clickhouse/driver"
	"github.com/pressly/goose/v3"
)

//go:embed migrations/*.sql
var MigrationsFS embed.FS

// MigrationTableName is the Inngest-specific goose migration tracking table
// name so Migrate never mistakes another application's generic goose_db_version
// table for an existing Inngest ClickHouse installation.
const MigrationTableName = "inngest_goose_db_version"

// MigrateOptions configures Migrate.
type MigrateOptions struct {
	// AllowExistingDatabase permits migrating a non-empty remote/cloud database
	// that does not yet contain an inngest_goose_db_version table.
	AllowExistingDatabase bool
}

// Migrate applies all embedded ClickHouse migrations via goose using h.SQLDB.
//
// The migrations unconditionally apply RBAC GRANT statements to:
//   - `inngest` (read/write on tables & views)
//   - `inngest_readonly` (SELECT on all tables & views)
//   - `inngest_insights` (SELECT only on the SQL SECURITY DEFINER `insights_*` views)
//
// Managed local subprocess mode bootstraps all three users automatically;
// remote self-hosted and ClickHouse Cloud deployments must create them beforehand:
//
//	CREATE USER IF NOT EXISTS inngest IDENTIFIED BY '<password>';
//	CREATE USER IF NOT EXISTS inngest_readonly IDENTIFIED BY '<readonly_password>'
//	  SETTINGS readonly = 2;
//	CREATE USER IF NOT EXISTS inngest_insights IDENTIFIED BY '<insights_password>'
//	  SETTINGS readonly = 2;
//
// For non-local handles (remote/cloud), Migrate refuses to adopt a non-empty
// database that lacks inngest_goose_db_version unless opts.AllowExistingDatabase is set.
func Migrate(ctx context.Context, h *driver.Handle, opts MigrateOptions) error {
	if h == nil || h.SQLDB == nil {
		return fmt.Errorf("clickhouse: handle and SQLDB must be initialized before migrating")
	}

	if !h.Caps.IsLocal && !opts.AllowExistingDatabase {
		if err := ensureSafeRemoteDatabase(ctx, h); err != nil {
			return err
		}
	}

	subFS, err := fs.Sub(MigrationsFS, "migrations")
	if err != nil {
		return fmt.Errorf("clickhouse: loading embedded migrations: %w", err)
	}

	provider, err := goose.NewProvider(
		goose.DialectClickHouse,
		h.SQLDB,
		subFS,
		goose.WithTableName(MigrationTableName),
	)
	if err != nil {
		return fmt.Errorf("clickhouse: initializing goose provider: %w", err)
	}

	if _, err := provider.Up(ctx); err != nil {
		if !h.Caps.IsLocal {
			return fmt.Errorf("clickhouse: applying migrations (ensure ClickHouse users `inngest`, `inngest_readonly`, and `inngest_insights` exist and the migration user has ACCESS MANAGEMENT): %w", err)
		}
		return fmt.Errorf("clickhouse: applying migrations: %w", err)
	}

	return nil
}

func ensureSafeRemoteDatabase(ctx context.Context, h *driver.Handle) error {
	var totalTables, hasInngestGoose uint64
	if err := h.SQLDB.QueryRowContext(ctx, `
		SELECT count(), countIf(name = $1)
		FROM system.tables
		WHERE database = currentDatabase()
	`, MigrationTableName).Scan(&totalTables, &hasInngestGoose); err != nil {
		return fmt.Errorf("clickhouse: inspecting existing tables in database %q: %w", h.Database, err)
	}
	if totalTables > 0 && hasInngestGoose == 0 {
		return fmt.Errorf(
			"clickhouse: refusing to migrate non-empty database %q (%d existing table(s) without %s); use a dedicated ClickHouse database or enable AllowExistingDatabase",
			h.Database, totalTables, MigrationTableName,
		)
	}
	return nil
}

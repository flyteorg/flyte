package migrations

import (
	"context"
	"embed"

	"github.com/jmoiron/sqlx"

	"github.com/flyteorg/flyte/v2/flytestdlib/database"
)

//go:embed sql/*.sql
var migrationFS embed.FS

// RunMigrations applies all pending runs service migrations, then fills in data that SQL
// alone cannot derive.
func RunMigrations(ctx context.Context, db *sqlx.DB) error {
	if err := database.Migrate(ctx, db, "runs", migrationFS); err != nil {
		return err
	}
	return BackfillTaskEntrypoints(ctx, db)
}

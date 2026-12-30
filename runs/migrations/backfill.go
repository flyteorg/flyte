package migrations

import (
	"context"
	"fmt"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"google.golang.org/protobuf/proto"

	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
)

const taskEntrypointBackfillBatch = 500

// backfillTaskEntrypoints sets tasks.is_entrypoint from TaskTemplate.metadata.is_entrypoint in
// task_spec for rows that predate the column or were written by a replica that does not know it.
// It only touches NULL rows, so it is idempotent, safe to run from several replicas at once, and
// a single empty query once every row is filled.
func backfillTaskEntrypoints(ctx context.Context, db *sqlx.DB) error {
	type taskRow struct {
		Project  string `db:"project"`
		Domain   string `db:"domain"`
		Name     string `db:"name"`
		Version  string `db:"version"`
		TaskSpec []byte `db:"task_spec"`
	}

	filled := 0
	for {
		var rows []taskRow
		if err := db.SelectContext(ctx, &rows,
			`SELECT project, domain, name, version, task_spec FROM tasks WHERE is_entrypoint IS NULL LIMIT $1`,
			taskEntrypointBackfillBatch); err != nil {
			return fmt.Errorf("failed to read tasks to backfill is_entrypoint: %w", err)
		}
		if len(rows) == 0 {
			break
		}

		projects := make([]string, len(rows))
		domains := make([]string, len(rows))
		names := make([]string, len(rows))
		versions := make([]string, len(rows))
		entrypoints := make([]bool, len(rows))
		for i, row := range rows {
			projects[i], domains[i], names[i], versions[i] = row.Project, row.Domain, row.Name, row.Version
			spec := &task.TaskSpec{}
			if err := proto.Unmarshal(row.TaskSpec, spec); err != nil {
				// Store false rather than leaving NULL so the row is not selected again forever.
				logger.Warnf(ctx, "failed to decode task_spec of %s/%s/%s@%s, backfilling is_entrypoint=false: %v",
					row.Project, row.Domain, row.Name, row.Version, err)
				continue
			}
			entrypoints[i] = spec.GetTaskTemplate().GetMetadata().GetIsEntrypoint()
		}

		if _, err := db.ExecContext(ctx, `
UPDATE tasks AS t SET is_entrypoint = v.is_entrypoint
FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::boolean[])
	AS v(project, domain, name, version, is_entrypoint)
WHERE t.project = v.project AND t.domain = v.domain AND t.name = v.name AND t.version = v.version
	AND t.is_entrypoint IS NULL`,
			pq.Array(projects), pq.Array(domains), pq.Array(names), pq.Array(versions), pq.Array(entrypoints)); err != nil {
			return fmt.Errorf("failed to backfill tasks.is_entrypoint: %w", err)
		}
		filled += len(rows)
		if len(rows) < taskEntrypointBackfillBatch {
			break
		}
	}

	if filled > 0 {
		logger.Infof(ctx, "Backfilled tasks.is_entrypoint for %d task versions", filled)
	}
	return nil
}

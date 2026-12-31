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

type entrypointBackfillRow struct {
	Project  string `db:"project"`
	Domain   string `db:"domain"`
	Name     string `db:"name"`
	Version  string `db:"version"`
	TaskSpec []byte `db:"task_spec"`
}

// BackfillTaskEntrypoints sets tasks.is_entrypoint from TaskTemplate.metadata.is_entrypoint in
// task_spec for rows that predate the column or were written by a replica that does not know it.
// It only touches NULL rows, so it is idempotent, safe to run from several replicas at once, and a
// single partial-index lookup once every row is filled. It skips rows locked by someone else; see
// FillTaskEntrypoints for readers that need them.
func BackfillTaskEntrypoints(ctx context.Context, db *sqlx.DB) error {
	var pending bool
	if err := db.GetContext(ctx, &pending, `SELECT EXISTS (SELECT 1 FROM tasks WHERE is_entrypoint IS NULL)`); err != nil {
		return fmt.Errorf("failed to check for tasks to backfill is_entrypoint: %w", err)
	}
	if !pending {
		return nil
	}

	filled := 0
	var after entrypointBackfillRow
	for {
		rows, err := backfillTaskEntrypointBatch(ctx, db, after)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		filled += len(rows)
		after = rows[len(rows)-1]
	}
	logger.Infof(ctx, "Backfilled tasks.is_entrypoint for %d task versions", filled)
	return nil
}

// FillTaskEntrypoints sets tasks.is_entrypoint for the NULL rows matching where, a condition on tasks
// with placeholders from $1. During a rolling upgrade such rows can appear after startup, so readers
// that filter on the column call it when they see one. Unlike BackfillTaskEntrypoints it waits for
// rows locked by a deploy or another backfill, one at a time and without holding other locks, so it
// cannot deadlock with them. A row whose task_spec changes meanwhile stays NULL: check again after.
func FillTaskEntrypoints(ctx context.Context, db *sqlx.DB, where string, args []any) error {
	// Fills all it can in bulk, which leaves only the locked rows to go through one by one.
	if err := BackfillTaskEntrypoints(ctx, db); err != nil {
		return err
	}
	var rows []entrypointBackfillRow
	if err := db.SelectContext(ctx, &rows, `
		SELECT project, domain, name, version, task_spec FROM tasks
		WHERE is_entrypoint IS NULL AND (`+where+`)`, args...); err != nil {
		return fmt.Errorf("failed to read tasks to fill is_entrypoint: %w", err)
	}
	for _, row := range rows {
		if _, err := db.ExecContext(ctx, `
			UPDATE tasks SET is_entrypoint = $1
			WHERE project = $2 AND domain = $3 AND name = $4 AND version = $5
				AND is_entrypoint IS NULL AND task_spec IS NOT DISTINCT FROM $6`,
			row.isEntrypoint(ctx), row.Project, row.Domain, row.Name, row.Version, row.TaskSpec); err != nil {
			return fmt.Errorf("failed to fill tasks.is_entrypoint: %w", err)
		}
	}
	return nil
}

// isEntrypoint reads the flag from task_spec. A spec that cannot be decoded counts as false rather
// than leaving NULL, so the row is not selected again forever.
func (row entrypointBackfillRow) isEntrypoint(ctx context.Context) bool {
	spec := &task.TaskSpec{}
	if err := proto.Unmarshal(row.TaskSpec, spec); err != nil {
		logger.Warnf(ctx, "failed to decode task_spec of %s/%s/%s@%s, backfilling is_entrypoint=false: %v",
			row.Project, row.Domain, row.Name, row.Version, err)
		return false
	}
	return spec.GetTaskTemplate().GetMetadata().GetIsEntrypoint()
}

// backfillTaskEntrypointBatch fills the next batch of rows after the given primary key and returns
// them. The rows stay locked from read to write, so a concurrent deploy cannot change task_spec
// in between. Rows someone else has locked are being deployed or filled already; skipping them keeps
// this from waiting on unrelated deploys.
func backfillTaskEntrypointBatch(ctx context.Context, db *sqlx.DB, after entrypointBackfillRow) ([]entrypointBackfillRow, error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var rows []entrypointBackfillRow
	if err := tx.SelectContext(ctx, &rows, `
		SELECT project, domain, name, version, task_spec FROM tasks
		WHERE is_entrypoint IS NULL AND (project, domain, name, version) > ($1, $2, $3, $4)
		ORDER BY project, domain, name, version
		LIMIT $5
		FOR UPDATE SKIP LOCKED`,
		after.Project, after.Domain, after.Name, after.Version, taskEntrypointBackfillBatch); err != nil {
		return nil, fmt.Errorf("failed to read tasks to backfill is_entrypoint: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}

	projects := make([]string, len(rows))
	domains := make([]string, len(rows))
	names := make([]string, len(rows))
	versions := make([]string, len(rows))
	entrypoints := make([]bool, len(rows))
	for i, row := range rows {
		projects[i], domains[i], names[i], versions[i] = row.Project, row.Domain, row.Name, row.Version
		entrypoints[i] = row.isEntrypoint(ctx)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks AS t SET is_entrypoint = v.is_entrypoint
		FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::boolean[])
			AS v(project, domain, name, version, is_entrypoint)
		WHERE t.project = v.project AND t.domain = v.domain AND t.name = v.name AND t.version = v.version`,
		pq.Array(projects), pq.Array(domains), pq.Array(names), pq.Array(versions), pq.Array(entrypoints)); err != nil {
		return nil, fmt.Errorf("failed to backfill tasks.is_entrypoint: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit tx: %w", err)
	}
	return rows, nil
}

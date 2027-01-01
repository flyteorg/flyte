-- Holds only the rows still to backfill, so finding out that there are none does not scan tasks.
-- Its own migration, so the ACCESS EXCLUSIVE lock adding the column takes is released before the
-- build scans the table.
CREATE INDEX IF NOT EXISTS idx_tasks_entrypoint_backfill ON tasks (project, domain, name, version)
	WHERE is_entrypoint IS NULL;

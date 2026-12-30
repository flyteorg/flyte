-- Add is_entrypoint to tasks: TaskTemplate.metadata.is_entrypoint, copied out of the serialized
-- task_spec at deploy time so ListTasks can apply its is_entrypoint known filter. task_spec is
-- protobuf and cannot be read in SQL, so existing rows start NULL and RunMigrations backfills them
-- from task_spec (see backfillTaskEntrypoints).
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS is_entrypoint BOOLEAN;

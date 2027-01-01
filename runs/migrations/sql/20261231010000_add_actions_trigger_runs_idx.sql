-- Partial index supporting the scheduler's count of a trigger's unfinished runs (ListRuns by
-- trigger name and phase), made on every firing of a trigger with a concurrency limit. Only root
-- actions started by a trigger are in it, so child actions add nothing to its size.
CREATE INDEX IF NOT EXISTS idx_actions_trigger_runs
    ON actions (project, domain, trigger_task_name, trigger_name, phase)
    WHERE trigger_name IS NOT NULL AND parent_action_name IS NULL;

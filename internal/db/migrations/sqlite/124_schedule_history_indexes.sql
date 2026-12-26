-- Run and activation history grows without bound unless a retention count is
-- set, and every schedule view asks each schedule the same few questions:
-- which run is in flight, when did it last succeed or fail, did the latest
-- publication work. These indexes answer each question with a seek, so the
-- cost does not depend on how much history a schedule has.
--
-- The run indexes are partial, one per question. An index over every status
-- would also match the questions about start times, and the planner takes it
-- for those once it has table statistics: it then reads and sorts all the runs
-- that succeeded to find the last one.

-- Newest failure of each kind, and the failures since the last success. SQLite
-- uses a partial index only when a query repeats one side of its OR, so the
-- count of failures has to ask for failed OR timed_out in this order.
CREATE INDEX IF NOT EXISTS idx_schedule_runs_unsuccessful
    ON schedule_runs (schedule_id, status, id DESC)
    WHERE (status = 'failed' OR status = 'timed_out') OR status = 'interrupted';

-- Last success by id and by start time, and the run in flight.
CREATE INDEX IF NOT EXISTS idx_schedule_runs_succeeded_id
    ON schedule_runs (schedule_id, id DESC) WHERE status = 'succeeded';
CREATE INDEX IF NOT EXISTS idx_schedule_runs_succeeded
    ON schedule_runs (schedule_id, started_at DESC, id DESC) WHERE status = 'succeeded';
CREATE INDEX IF NOT EXISTS idx_schedule_runs_running
    ON schedule_runs (schedule_id, started_at DESC, id DESC) WHERE status = 'running';

-- Latest finished publication. Keep the predicate and the ordering aligned
-- with latestPublishingRunSQL: the planner only matches identical expressions.
CREATE INDEX IF NOT EXISTS idx_schedule_runs_publishing
    ON schedule_runs (schedule_id, (COALESCE(finished_at, started_at)) DESC, id DESC)
    WHERE publishes_data = 1
      AND status IN ('succeeded','failed','timed_out','interrupted','cancelled');

-- Newest activation of a schedule.
CREATE INDEX IF NOT EXISTS idx_schedule_activations_schedule
    ON schedule_activations (app_id, schedule_id, id DESC);

-- The activation that owns runtime work now. It is read ahead of the newest
-- one, and almost no row matches, so this index stays small.
CREATE INDEX IF NOT EXISTS idx_schedule_activations_active
    ON schedule_activations (app_id, schedule_id, id DESC)
    WHERE status IN ('running', 'repairing');

-- A release is a successful deployment of a bundle. Rolling restarts only
-- change its serving generation. Count releases and read the newest ones
-- in deployment order without visiting unrelated attempts or activations.
-- The trailing column is always NULL here. Including it lets SQLite use
-- a covering index for the count without opening the deployments table.
CREATE INDEX IF NOT EXISTS idx_deployments_releases
    ON deployments (app_id, id DESC, serving_activation_id)
    WHERE status = 'succeeded' AND serving_activation_id IS NULL;

-- Only these attempts can require repair. Keep this predicate aligned with
-- deploymentRepairConditionSQL. A later success clears the fence at read time.
CREATE INDEX IF NOT EXISTS idx_deployments_repair_candidates ON deployments (app_id, id DESC)
    WHERE status IN ('pending', 'failed')
      AND (producer_barrier_entered = 1 OR prior_schedule_snapshot_recorded = 0);

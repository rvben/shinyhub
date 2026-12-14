-- An unsuccessful settings restore prevents reactivation of the old bundle.
-- Unlike uncertain data publication, it does not require a producer to repair.
ALTER TABLE deployments ADD COLUMN settings_repair_required INTEGER NOT NULL DEFAULT 0
    CHECK (settings_repair_required IN (0, 1));

DROP INDEX IF EXISTS idx_deployments_repair_candidates;
CREATE INDEX idx_deployments_repair_candidates ON deployments (app_id, id DESC)
    WHERE status IN ('pending', 'failed')
      AND (producer_barrier_entered = 1 OR prior_schedule_snapshot_recorded = 0 OR settings_repair_required = 1);

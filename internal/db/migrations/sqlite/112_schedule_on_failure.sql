-- on_failure is what a data-publishing schedule's failed run means for the
-- app's consumers.
--   quarantine   - the run may have left the data partially written, so the
--                  app stops serving until a later run succeeds.
--   keep_serving - the operator declares that the producer publishes
--                  atomically, so a failed run leaves the earlier data intact
--                  and the app keeps serving it.
-- Existing schedules, runs and snapshots read as 'quarantine': nothing about
-- them proves atomic publication, and that is the behaviour they ran under.
--
-- schedule_runs carries the policy the run was admitted with. Completion and
-- startup recovery of a run orphaned by a restart both read the run's own
-- value, so editing the schedule mid-run cannot change what that run's failure
-- means. Runs that prove a deployment (trigger 'deploy') are always stored as
-- 'quarantine', whatever the schedule says.
ALTER TABLE app_schedules ADD COLUMN on_failure TEXT NOT NULL DEFAULT 'quarantine' CHECK (on_failure IN ('quarantine', 'keep_serving'));
ALTER TABLE schedule_runs ADD COLUMN on_failure TEXT NOT NULL DEFAULT 'quarantine' CHECK (on_failure IN ('quarantine', 'keep_serving'));
ALTER TABLE deployment_schedule_snapshots ADD COLUMN on_failure TEXT NOT NULL DEFAULT 'quarantine';
ALTER TABLE deployment_prior_schedule_snapshots ADD COLUMN on_failure TEXT NOT NULL DEFAULT 'quarantine';

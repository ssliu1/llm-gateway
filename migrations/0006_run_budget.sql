-- A spending cap per agent task. A task ("run") is a group of calls that belong together, see internal/budget.

-- The most one task of this key may cost. 0 means no cap.
ALTER TABLE api_keys ADD COLUMN run_budget_micros BIGINT NOT NULL DEFAULT 0 AFTER monthly_budget_micros;

-- run_id is <hash of the task's start>-<start time in milliseconds>, or '' for a call without a task.
-- The totals of a task are added up from these rows. The hash says nothing about the text it was made from.
ALTER TABLE usage_events
  ADD COLUMN run_id VARCHAR(64) NOT NULL DEFAULT '',
  ADD KEY idx_run (run_id, created_at);

-- Tasks that had a call refused because of the cap. Refused calls have no row in usage_events.
CREATE TABLE run_stops (
  run_id     VARCHAR(64) NOT NULL PRIMARY KEY,
  key_id     BIGINT      NOT NULL,
  cap_micros BIGINT      NOT NULL,  -- the cap at that time
  stopped_at DATETIME(3) NOT NULL,
  KEY idx_time (stopped_at)
) ENGINE=InnoDB;

-- v0.4: admin users, audit log and the hourly usage rollup.

CREATE TABLE admins (
  id            BIGINT AUTO_INCREMENT PRIMARY KEY,
  username      VARCHAR(64)  NOT NULL UNIQUE,
  password_hash VARCHAR(100) NOT NULL,  -- bcrypt
  created_at    DATETIME(3)  NOT NULL DEFAULT (UTC_TIMESTAMP(3))
) ENGINE=InnoDB;

-- Who changed what and when. before_json / after_json hold the object before and after the change
-- (the columns are not called "before"/"after" because BEFORE is a reserved word in MySQL).
-- Secrets (API key hashes, provider credentials) are never written here.
CREATE TABLE audit_logs (
  id          BIGINT AUTO_INCREMENT PRIMARY KEY,
  admin_id    BIGINT       NOT NULL,
  admin_name  VARCHAR(64)  NOT NULL,
  action      VARCHAR(64)  NOT NULL,
  target      VARCHAR(255) NOT NULL,
  before_json JSON         NULL,
  after_json  JSON         NULL,
  created_at  DATETIME(3)  NOT NULL DEFAULT (UTC_TIMESTAMP(3)),
  KEY idx_time (created_at)
) ENGINE=InnoDB;

-- Hourly rollup of usage_events. The console reads this table, so queries over months stay fast.
-- The aggregator recomputes recent hours from usage_events and overwrites the rows (idempotent), see internal/usage/hourly.go.
CREATE TABLE usage_hourly (
  hour            DATETIME     NOT NULL,   -- UTC, truncated to the hour
  key_id          BIGINT       NOT NULL,
  model_alias     VARCHAR(128) NOT NULL,
  provider_id     BIGINT       NOT NULL,
  requests        INT          NOT NULL DEFAULT 0,
  cached_requests INT          NOT NULL DEFAULT 0,
  tokens_in       BIGINT       NOT NULL DEFAULT 0,
  tokens_out      BIGINT       NOT NULL DEFAULT 0,
  cost_micros     BIGINT       NOT NULL DEFAULT 0,
  errors          INT          NOT NULL DEFAULT 0,
  latency_ms_sum  BIGINT       NOT NULL DEFAULT 0,
  PRIMARY KEY (hour, key_id, model_alias, provider_id),
  KEY idx_key_hour (key_id, hour)
) ENGINE=InnoDB;

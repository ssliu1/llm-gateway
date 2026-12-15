-- v0.1 initial schema: tenants, keys, providers, model routes, usage details, config version.
-- Money is always stored as integer micro-units (1 currency unit = 1,000,000 micros) to avoid floating-point error.

CREATE TABLE orgs (
  id         BIGINT AUTO_INCREMENT PRIMARY KEY,
  name       VARCHAR(128) NOT NULL UNIQUE,
  created_at DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
) ENGINE=InnoDB;

CREATE TABLE projects (
  id     BIGINT AUTO_INCREMENT PRIMARY KEY,
  org_id BIGINT       NOT NULL,
  name   VARCHAR(128) NOT NULL,
  UNIQUE KEY uk_org_name (org_id, name)
) ENGINE=InnoDB;

CREATE TABLE api_keys (
  id                    BIGINT AUTO_INCREMENT PRIMARY KEY,
  project_id            BIGINT      NOT NULL,
  key_hash              CHAR(64)    NOT NULL,           -- hex SHA-256 of the plaintext key; plaintext is never stored
  prefix                VARCHAR(16) NOT NULL,           -- first characters of the plaintext, used to recognize the key in the UI
  rpm                   INT         NOT NULL DEFAULT 0, -- 0 means unlimited
  tpm                   INT         NOT NULL DEFAULT 0,
  max_concurrency       INT         NOT NULL DEFAULT 0,
  daily_budget_micros   BIGINT      NOT NULL DEFAULT 0,
  monthly_budget_micros BIGINT      NOT NULL DEFAULT 0,
  model_allowlist       JSON        NULL,               -- NULL or an empty array means no restriction
  disabled              TINYINT(1)  NOT NULL DEFAULT 0,
  created_at            DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  UNIQUE KEY uk_key_hash (key_hash)
) ENGINE=InnoDB;

CREATE TABLE providers (
  id         BIGINT AUTO_INCREMENT PRIMARY KEY,
  name       VARCHAR(64)  NOT NULL UNIQUE,
  kind       ENUM('openai_compat','anthropic','mock') NOT NULL,
  base_url   VARCHAR(255) NOT NULL,
  secret_enc TEXT         NULL,   -- provider credential; AES-GCM encrypted from v0.4, plaintext before that
  enabled    TINYINT(1)   NOT NULL DEFAULT 1
) ENGINE=InnoDB;

CREATE TABLE models (
  id          BIGINT AUTO_INCREMENT PRIMARY KEY,
  alias       VARCHAR(128) NOT NULL UNIQUE,
  description VARCHAR(255) NOT NULL DEFAULT ''
) ENGINE=InnoDB;

CREATE TABLE model_routes (
  id             BIGINT AUTO_INCREMENT PRIMARY KEY,
  model_id       BIGINT       NOT NULL,
  provider_id    BIGINT       NOT NULL,
  upstream_model VARCHAR(128) NOT NULL,
  priority       INT          NOT NULL DEFAULT 0,  -- lower number means higher priority
  weight         INT          NOT NULL DEFAULT 1,
  enabled        TINYINT(1)   NOT NULL DEFAULT 1,
  KEY idx_model (model_id)
) ENGINE=InnoDB;

-- request_id is the primary key: writing the same event twice (INSERT IGNORE) keeps only one row. Client retries are stopped elsewhere (Redis check, then the balance ledger).
CREATE TABLE usage_events (
  request_id        VARCHAR(64)  NOT NULL PRIMARY KEY,
  key_id            BIGINT       NOT NULL,
  project_id        BIGINT       NOT NULL,
  org_id            BIGINT       NOT NULL,
  model_alias       VARCHAR(128) NOT NULL,
  provider_id       BIGINT       NOT NULL DEFAULT 0,
  upstream_model    VARCHAR(128) NOT NULL DEFAULT '',
  prompt_tokens     INT          NOT NULL DEFAULT 0,
  completion_tokens INT          NOT NULL DEFAULT 0,
  cost_micros       BIGINT       NOT NULL DEFAULT 0,
  cached            TINYINT(1)   NOT NULL DEFAULT 0,
  latency_ms        INT          NOT NULL DEFAULT 0,
  ttft_ms           INT          NOT NULL DEFAULT 0,
  status            INT          NOT NULL,
  created_at        DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  KEY idx_key_time (key_id, created_at),
  KEY idx_time (created_at)
) ENGINE=InnoDB;

CREATE TABLE config_version (
  id      INT    NOT NULL PRIMARY KEY,
  version BIGINT NOT NULL
) ENGINE=InnoDB;
INSERT INTO config_version (id, version) VALUES (1, 1);

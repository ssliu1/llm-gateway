-- v0.1 初始表结构：租户、Key、供应商、模型路由、用量明细、配置版本。
-- 金额一律用整数微元（1 元 = 1,000,000 微元），避免浮点误差。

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
  key_hash              CHAR(64)    NOT NULL,           -- SHA-256(明文 key) 的十六进制，不存明文
  prefix                VARCHAR(16) NOT NULL,           -- 明文前几位，界面上用来辨认
  rpm                   INT         NOT NULL DEFAULT 0, -- 0 表示不限
  tpm                   INT         NOT NULL DEFAULT 0,
  max_concurrency       INT         NOT NULL DEFAULT 0,
  daily_budget_micros   BIGINT      NOT NULL DEFAULT 0,
  monthly_budget_micros BIGINT      NOT NULL DEFAULT 0,
  model_allowlist       JSON        NULL,               -- NULL 或空数组表示不限制
  disabled              TINYINT(1)  NOT NULL DEFAULT 0,
  created_at            DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  UNIQUE KEY uk_key_hash (key_hash)
) ENGINE=InnoDB;

CREATE TABLE providers (
  id         BIGINT AUTO_INCREMENT PRIMARY KEY,
  name       VARCHAR(64)  NOT NULL UNIQUE,
  kind       ENUM('openai_compat','anthropic','mock') NOT NULL,
  base_url   VARCHAR(255) NOT NULL,
  secret_enc TEXT         NULL,   -- 供应商凭证；v0.4 起 AES-GCM 加密，之前是明文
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
  priority       INT          NOT NULL DEFAULT 0,  -- 数字越小越优先
  weight         INT          NOT NULL DEFAULT 1,
  enabled        TINYINT(1)   NOT NULL DEFAULT 1,
  KEY idx_model (model_id)
) ENGINE=InnoDB;

-- request_id 是主键：同一请求重复写入（INSERT IGNORE）只会留一条，是幂等的第二道防线。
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

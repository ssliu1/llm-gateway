-- v0.2 billing: price list, org accounts and the balance ledger.
-- Money is stored as integer micro-units. Timestamps use UTC explicitly so the Go side and MySQL agree.

CREATE TABLE prices (
  id                     BIGINT AUTO_INCREMENT PRIMARY KEY,
  provider_id            BIGINT       NOT NULL,
  upstream_model         VARCHAR(128) NOT NULL,
  input_per_mtok_micros  BIGINT       NOT NULL,  -- price of one million input tokens
  output_per_mtok_micros BIGINT       NOT NULL,
  effective_from         DATETIME(3)  NOT NULL DEFAULT (UTC_TIMESTAMP(3)),
  KEY idx_lookup (provider_id, upstream_model, effective_from)
) ENGINE=InnoDB;

-- balance_micros is spendable money; frozen_micros is money reserved by in-flight requests.
-- The CHECK constraints are a last safety net: even a buggy statement can never make either negative.
CREATE TABLE accounts (
  org_id         BIGINT NOT NULL PRIMARY KEY,
  balance_micros BIGINT NOT NULL DEFAULT 0,
  frozen_micros  BIGINT NOT NULL DEFAULT 0,
  CONSTRAINT chk_balance CHECK (balance_micros >= 0),
  CONSTRAINT chk_frozen CHECK (frozen_micros >= 0)
) ENGINE=InnoDB;

-- Ledger. UNIQUE(request_id, type) makes freeze/settle/release each happen at most once per request.
--   topup:   amount = money added
--   freeze:  amount = money reserved
--   settle:  amount = money actually charged (the rest of the reservation is returned)
--   release: amount = 0, the reservation was returned in full (reconciliation or failed request)
CREATE TABLE balance_txns (
  id           BIGINT AUTO_INCREMENT PRIMARY KEY,
  org_id       BIGINT       NOT NULL,
  request_id   VARCHAR(64)  NOT NULL,
  type         ENUM('topup','freeze','settle','release') NOT NULL,
  amount_micros BIGINT      NOT NULL,
  created_at   DATETIME(3)  NOT NULL DEFAULT (UTC_TIMESTAMP(3)),
  UNIQUE KEY uk_request_type (request_id, type),
  KEY idx_org_time (org_id, created_at),
  KEY idx_type_time (type, created_at)
) ENGINE=InnoDB;

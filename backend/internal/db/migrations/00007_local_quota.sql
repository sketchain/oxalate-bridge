-- +goose Up
-- v0.7.0: the bridge estimates every account's quota itself from the
-- anthropic-ratelimit-unified-* headers of Claude's responses (CPA runs with
-- passthrough-headers: true); the cpa-quota plugin is no longer used. It also
-- talks to CPA's management API when an account has a management key.

-- The cpa-quota identity and token are gone; tier is set by the admin now.
ALTER TABLE accounts DROP COLUMN quota_token_enc;
ALTER TABLE accounts DROP COLUMN instance;
UPDATE accounts SET tier = 'max20x' WHERE tier = '';
-- auth_index is now the optional CPA credential index the management API
-- acts on ('' = the only Claude credential of the CPA).
ALTER TABLE accounts
    ADD COLUMN manual_k               double precision CHECK (manual_k IS NULL OR manual_k > 0),
    -- Encrypted like cpa_key_enc; NULL = no management key.
    ADD COLUMN management_key_enc     bytea,
    -- NULL = inherit the global setting.
    ADD COLUMN exposed_models         text[],
    ADD COLUMN probe_model            text,
    ADD COLUMN probe_interval_seconds integer CHECK (probe_interval_seconds IS NULL OR probe_interval_seconds >= 30);

-- Cost accounting quality of the request's usage (pricing.Quality*): '' when
-- the response reported no usage, 'complete' when every token was classified.
ALTER TABLE request_logs ADD COLUMN accounting text NOT NULL DEFAULT '';
CREATE INDEX request_logs_account ON request_logs (account_id, created_at);

-- One row per upstream attempt whose response carried unified quota headers.
-- Times are Unix nanoseconds (the estimator's unit); 0 = unknown.
CREATE TABLE quota_reports (
    id         bigserial PRIMARY KEY,
    account_id uuid        NOT NULL,
    request_id uuid        NOT NULL,
    at_ns      bigint      NOT NULL,
    status     text        NOT NULL DEFAULT ''
);
CREATE INDEX quota_reports_account_time ON quota_reports (account_id, at_ns);

CREATE TABLE quota_report_windows (
    report_id    bigint           NOT NULL REFERENCES quota_reports (id) ON DELETE CASCADE,
    account_id   uuid             NOT NULL,
    limit_key    text             NOT NULL,
    seconds      bigint           NOT NULL,
    at_ns        bigint           NOT NULL,
    used_percent double precision NOT NULL,
    reset_ns     bigint           NOT NULL DEFAULT 0,
    PRIMARY KEY (report_id, limit_key, seconds)
);
CREATE INDEX quota_report_windows_lookup ON quota_report_windows (account_id, limit_key, seconds, at_ns);

-- Estimator state (ported from cpa-quota's ccbilling). Only the holder of
-- the estimator advisory lock writes these tables.
CREATE TABLE quota_streams (
    account_id uuid        PRIMARY KEY,
    state      jsonb       NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE quota_segments (
    id         bigserial PRIMARY KEY,
    account_id uuid             NOT NULL,
    block_ns   bigint           NOT NULL,
    at_ns      bigint           NOT NULL,
    cost_usd   double precision NOT NULL,
    gain       double precision NOT NULL,
    models     jsonb
);
CREATE INDEX quota_segments_account_time ON quota_segments (account_id, at_ns);

CREATE TABLE quota_k_buckets (
    account_id uuid             NOT NULL,
    bucket_ns  bigint           NOT NULL,
    gain_5h    double precision NOT NULL,
    gain_7d    double precision NOT NULL,
    PRIMARY KEY (account_id, bucket_ns)
);

CREATE TABLE quota_blocks (
    account_id     uuid             NOT NULL,
    start_at       timestamptz      NOT NULL,
    end_at         timestamptz      NOT NULL,
    segments       integer          NOT NULL,
    excluded       integer          NOT NULL,
    gain           double precision NOT NULL,
    cost_usd       double precision NOT NULL,
    clean_gain     double precision NOT NULL,
    clean_cost_usd double precision NOT NULL,
    reference      double precision NOT NULL,
    reference_mode text             NOT NULL,
    clean          boolean          NOT NULL,
    PRIMARY KEY (account_id, start_at)
);

CREATE TABLE quota_estimates (
    account_id              uuid             PRIMARY KEY,
    tier                    text             NOT NULL,
    state                   text             NOT NULL,
    basis                   text             NOT NULL,
    k                       double precision,
    k_source                text             NOT NULL,
    totals_from             text             NOT NULL,
    safety_factor           double precision NOT NULL,
    used_5h                 double precision NOT NULL,
    reset_5h                timestamptz,
    used_7d                 double precision NOT NULL,
    reset_7d                timestamptz,
    five_hour_total_usd     double precision NOT NULL,
    weekly_total_usd        double precision NOT NULL,
    remaining_five_hour_usd double precision NOT NULL,
    remaining_week_usd      double precision NOT NULL,
    clean_blocks            integer          NOT NULL,
    total_blocks            integer          NOT NULL,
    segments                integer          NOT NULL,
    excluded_segments       integer          NOT NULL,
    ratio                   double precision NOT NULL,
    observed_at             timestamptz,
    estimated_at            timestamptz      NOT NULL,
    detail                  jsonb            NOT NULL
);

CREATE TABLE quota_k_trend_daily (
    account_id        uuid             NOT NULL,
    day               date             NOT NULL,
    gain_5h           double precision NOT NULL,
    gain_7d           double precision NOT NULL,
    k                 double precision,
    segments          integer          NOT NULL,
    excluded_segments integer          NOT NULL,
    cost_usd          double precision NOT NULL,
    gain              double precision NOT NULL,
    updated_at        timestamptz      NOT NULL DEFAULT now(),
    PRIMARY KEY (account_id, day)
);

-- Model quota multipliers, pooled over every account (one row).
CREATE TABLE quota_model_weights (
    id         boolean     PRIMARY KEY DEFAULT true CHECK (id),
    enabled    boolean     NOT NULL,
    basis      text        NOT NULL,
    effective  jsonb       NOT NULL,
    estimate   jsonb       NOT NULL,
    models     jsonb       NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE quota_calibrations (
    id         bigserial PRIMARY KEY,
    account_id uuid   NOT NULL,
    item       jsonb  NOT NULL,
    started_ns bigint NOT NULL,
    ended_ns   bigint NOT NULL DEFAULT 0,
    result     jsonb
);
CREATE INDEX quota_calibrations_started ON quota_calibrations (started_ns);

-- Bumped by every estimator write, so other replicas reload their caches.
CREATE TABLE quota_estimator_state (
    id         boolean     PRIMARY KEY DEFAULT true CHECK (id),
    generation bigint      NOT NULL,
    holder     text        NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- Every call made with an account's CPA management key.
CREATE TABLE management_key_uses (
    id          uuid PRIMARY KEY,
    account_id  uuid        NOT NULL,
    method      text        NOT NULL,
    path        text        NOT NULL,
    reason      text        NOT NULL,
    status_code integer     NOT NULL DEFAULT 0,
    error       text        NOT NULL DEFAULT '',
    operator_id uuid,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX management_key_uses_account ON management_key_uses (account_id, created_at DESC, id DESC);
CREATE INDEX management_key_uses_created ON management_key_uses (created_at);

-- Probe requests sent to check whether CPA cooled an account by mistake.
CREATE TABLE account_probes (
    id          uuid PRIMARY KEY,
    account_id  uuid        NOT NULL,
    model       text        NOT NULL,
    trigger     text        NOT NULL,
    ok          boolean     NOT NULL,
    status_code integer     NOT NULL DEFAULT 0,
    error       text        NOT NULL DEFAULT '',
    latency_ms  integer     NOT NULL DEFAULT 0,
    released    boolean     NOT NULL DEFAULT false,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX account_probes_account ON account_probes (account_id, created_at DESC, id DESC);
CREATE INDEX account_probes_created ON account_probes (created_at);

-- +goose Down
DROP TABLE account_probes;
DROP TABLE management_key_uses;
DROP TABLE quota_estimator_state;
DROP TABLE quota_calibrations;
DROP TABLE quota_model_weights;
DROP TABLE quota_k_trend_daily;
DROP TABLE quota_estimates;
DROP TABLE quota_blocks;
DROP TABLE quota_k_buckets;
DROP TABLE quota_segments;
DROP TABLE quota_streams;
DROP TABLE quota_report_windows;
DROP TABLE quota_reports;
DROP INDEX request_logs_account;
ALTER TABLE request_logs DROP COLUMN accounting;
ALTER TABLE accounts
    DROP COLUMN probe_interval_seconds,
    DROP COLUMN probe_model,
    DROP COLUMN exposed_models,
    DROP COLUMN management_key_enc,
    DROP COLUMN manual_k;
ALTER TABLE accounts ADD COLUMN instance text NOT NULL DEFAULT '';
ALTER TABLE accounts ADD COLUMN quota_token_enc bytea NOT NULL DEFAULT '\x';

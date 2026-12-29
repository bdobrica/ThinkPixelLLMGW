ALTER TABLE api_keys
    ADD COLUMN responses_budget jsonb,
    ADD COLUMN responses_reserved_nano_usd bigint NOT NULL DEFAULT 0,
    ADD CONSTRAINT api_keys_responses_budget check (
        (responses_budget IS NULL AND responses_reserved_nano_usd = 0 AND (left(key_hash, 1) <> 'R' OR NOT enabled))
        OR (
            responses_budget IS NOT NULL AND left(key_hash, 1) = 'R' AND expires_at IS NOT NULL
            AND (responses_budget->>'limit_nano_usd')::bigint IS NOT NULL
            AND responses_reserved_nano_usd >= 0
            AND responses_reserved_nano_usd <= (responses_budget->>'limit_nano_usd')::bigint
        )
    );

CREATE TABLE responses_budget_reservations (
    api_key_id uuid NOT NULL REFERENCES api_keys(id) ON DELETE CASCADE,
    request_id uuid NOT NULL,
    reserved_nano_usd bigint NOT NULL CHECK (reserved_nano_usd >= 0),
    measured_nano_usd bigint CHECK (measured_nano_usd BETWEEN 0 AND reserved_nano_usd),
    PRIMARY KEY (api_key_id, request_id)
);

UPDATE api_keys SET enabled=false WHERE responses_budget IS NOT NULL;
DROP TABLE responses_budget_reservations;
ALTER TABLE api_keys DROP CONSTRAINT api_keys_responses_budget,
    DROP COLUMN responses_reserved_nano_usd,
    DROP COLUMN responses_budget;

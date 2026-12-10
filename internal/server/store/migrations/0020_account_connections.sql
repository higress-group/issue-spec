CREATE TABLE account_connection_flows (
    token_hash bytea PRIMARY KEY,
    state jsonb NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX account_connection_flows_expiry ON account_connection_flows (expires_at);

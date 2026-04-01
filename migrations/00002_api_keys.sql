-- +goose Up
CREATE TABLE api_keys (
    id uuid PRIMARY KEY,
    merchant_id text NOT NULL,
    -- SHA-256 is enough, because a key has 128 random bits and cannot be guessed
    -- the way a password can.
    hash bytea NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now(),
    revoked_at timestamptz
);

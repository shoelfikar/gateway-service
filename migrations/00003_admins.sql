-- +goose Up
CREATE TABLE admins (
    id uuid PRIMARY KEY,
    email text NOT NULL UNIQUE CHECK (email = lower(email)),
    salt bytea NOT NULL,
    -- Argon2id. The settings are in admin.go.
    password_hash bytea NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- A deleted row is a revoked session.
CREATE TABLE sessions (
    -- SHA-256 of the token, for the same reason as in api_keys.
    hash bytea PRIMARY KEY,
    admin_id uuid NOT NULL REFERENCES admins,
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL
);
CREATE INDEX ON sessions (admin_id);

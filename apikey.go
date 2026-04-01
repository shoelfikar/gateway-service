package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var errNoMerchant = errors.New("the API key is missing, wrong or revoked")

// apiKey runs the api-key command. A new key is shown once and only its hash is
// stored.
func apiKey(ctx context.Context, db *pgxpool.Pool, args []string) (string, error) {
	switch {
	case len(args) == 2 && args[0] == "create" && args[1] != "":
		id, key := uuid.NewV7().String(), "pgw_"+rand.Text()
		hash := sha256.Sum256([]byte(key))
		_, err := db.Exec(ctx, "INSERT INTO api_keys (id, merchant_id, hash) VALUES ($1, $2, $3)", id, args[1], hash[:])
		return fmt.Sprintf("id  %s\nkey %s", id, key), err
	case len(args) == 2 && args[0] == "revoke":
		tag, err := db.Exec(ctx, "UPDATE api_keys SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL", args[1])
		if err == nil && tag.RowsAffected() == 0 {
			err = errors.New("no active key has this ID")
		}
		return "revoked", err
	}
	return "", errors.New("usage: api-key create <merchant ID> | api-key revoke <key ID>")
}

// merchantOf returns the owner of an API key.
func merchantOf(db *pgxpool.Pool) func(context.Context, string) (string, error) {
	return func(ctx context.Context, key string) (merchantID string, err error) {
		hash := sha256.Sum256([]byte(key))
		err = db.QueryRow(ctx, "SELECT merchant_id FROM api_keys WHERE hash = $1 AND revoked_at IS NULL", hash[:]).Scan(&merchantID)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", errNoMerchant
		}
		return merchantID, err
	}
}

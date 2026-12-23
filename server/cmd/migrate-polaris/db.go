package main

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

type dbPool = pgxpool.Pool

func openDB(ctx context.Context, url string) (*dbPool, error) {
	return pgxpool.New(ctx, url)
}

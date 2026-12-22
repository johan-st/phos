package testserver

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func Schema(archive string) string {
	digest := sha256.Sum256([]byte("phos:" + archive))
	return fmt.Sprintf("phos_%x", digest[:16])
}

// Postgres returns an isolated archive in the dedicated test database.
func Postgres(t testing.TB) (string, string) {
	t.Helper()
	dsn := os.Getenv("PHOS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set PHOS_TEST_POSTGRES_DSN to run PostgreSQL integration tests")
	}
	name := uuid.NewString()
	schema := Schema(name)
	t.Cleanup(func() {
		ctx := context.Background()
		db, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Error("could not connect to test database for cleanup")
			return
		}
		defer db.Close(ctx)
		if _, err = db.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	return dsn, name
}

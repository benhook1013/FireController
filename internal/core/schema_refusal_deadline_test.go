package core

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestSchemaCompatibilityRefusalSurvivesCleanupDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := schemaBackfillStore(t)
		defer s.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		expected := Fail("schema_invalid", "The retained project handle namespace is occupied.", 500)
		err := s.EnsureSchemaWithCompatibility(ctx, "refusal_probe", [][]string{{"CREATE TABLE refusal_probe(value TEXT)"}},
			func(ctx context.Context, conn *sql.Conn, _ int) error {
				// A predecessor check can establish a concrete refusal
				// while live, then reach rollback after budget expiry.
				if _, err := conn.ExecContext(ctx, `CREATE TABLE refusal_probe_staged(value TEXT)`); err != nil {
					t.Fatal(err)
				}
				<-ctx.Done()
				return expected
			}, nil)
		if !errors.Is(err, expected) {
			t.Fatalf("known compatibility refusal was overwritten: %v", err)
		}
		var count int
		if err := s.DB().QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name='refusal_probe_staged'`).Scan(&count); err != nil || count != 0 {
			t.Fatalf("staged schema was not rolled back: %d %v", count, err)
		}
	})
}

func TestSchemaCompatibilityCallbackCancellationIsNormalized(t *testing.T) {
	s := schemaBackfillStore(t)
	defer s.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := s.EnsureSchemaWithCompatibility(ctx, "canceled_probe", [][]string{{"CREATE TABLE canceled_probe(value TEXT)"}},
		func(ctx context.Context, conn *sql.Conn, _ int) error {
			if _, err := conn.ExecContext(ctx, `CREATE TABLE canceled_probe_staged(value TEXT)`); err != nil {
				t.Fatal(err)
			}
			cancel()
			<-ctx.Done()
			return ctx.Err()
		}, nil)
	requirePublicStorageOverload503(t, err)
	if classifyStorageOverload(err) != "canceled" {
		t.Fatalf("explicit caller cancellation lost its storage classification: %v", err)
	}
	var count int
	if err := s.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_schema WHERE name IN ('canceled_probe','canceled_probe_staged')`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("canceled compatibility work wrote retained schema: %d %v", count, err)
	}
	if err := s.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM metadata WHERE key='schema:canceled_probe'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("canceled compatibility work advanced schema metadata: %d %v", count, err)
	}
}

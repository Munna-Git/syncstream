package store

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"
)

// These tests need a real Postgres. They are skipped unless
// SYNCSTREAM_TEST_DATABASE_URL is set, for example:
//
//	make db-up
//	SYNCSTREAM_TEST_DATABASE_URL=postgres://syncstream:syncstream@localhost:5432/syncstream?sslmode=disable go test ./internal/store/
func openTestPostgres(t *testing.T) *Postgres {
	t.Helper()
	url := os.Getenv("SYNCSTREAM_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("SYNCSTREAM_TEST_DATABASE_URL not set; skipping Postgres tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p, err := OpenPostgres(ctx, url)
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

func TestPostgresContract(t *testing.T) {
	p := openTestPostgres(t)
	// A unique prefix per run, so reruns never see each other's rows.
	runContract(t, p, fmt.Sprintf("t%d-", time.Now().UnixNano()), func(roomID string) int {
		var n int
		if err := p.db.QueryRow(`SELECT count(*) FROM room_ops WHERE room_id = $1`, roomID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	})
}

func TestPostgresAccountsContract(t *testing.T) {
	p := openTestPostgres(t)
	runAccountsContract(t, p, fmt.Sprintf("p%d", time.Now().UnixNano()%1e9))
}

func TestPostgresMigrateTwice(t *testing.T) {
	p := openTestPostgres(t)
	// Running migrations again must be a no-op, as on every server restart.
	if err := p.migrate(context.Background()); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
}

func TestPostgresKeepsNewestSnapshots(t *testing.T) {
	p := openTestPostgres(t)
	ctx := context.Background()
	room := fmt.Sprintf("snap%d", time.Now().UnixNano())
	l, err := p.AcquireLease(ctx, room, "test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for seq := uint64(1); seq <= 6; seq++ {
		data := fmt.Sprintf(`{"seq":%d,"notes":{}}`, seq)
		if err := p.SaveSnapshot(ctx, l, seq, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := p.db.QueryRowContext(ctx, `SELECT count(*) FROM room_snapshots WHERE room_id = $1`, room).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != snapshotsKept {
		t.Fatalf("kept %d snapshots, want %d", n, snapshotsKept)
	}
	b, _, err := p.LoadRoom(ctx, room)
	if err != nil {
		t.Fatal(err)
	}
	if b.Seq != 6 {
		t.Fatalf("loaded snapshot seq %d, want 6", b.Seq)
	}
}

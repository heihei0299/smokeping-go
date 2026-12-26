package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/model"
)

func TestRoundSpoolsPerSamplePings(t *testing.T) {
	sp, err := openSpool(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sp.Close() })
	c := &Client{spool: sp, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	c.Round(context.Background(), model.Assignment{SeriesKey: "series-key"}, model.Round{
		ScheduledAt: mustTime(t),
		Sent:        3,
		Received:    2,
		PingsUS:     []uint32{1000, 3000},
	})
	rows, err := sp.db.Query(`SELECT payload FROM spool`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var count int
	var payload string
	for rows.Next() {
		count++
		if err := rows.Scan(&payload); err != nil {
			t.Fatal(err)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("spool rows = %d, want 1", count)
	}
	var wire agentproto.Round
	if err := json.Unmarshal([]byte(payload), &wire); err != nil {
		t.Fatalf("decode spooled payload: %v", err)
	}
	if len(wire.PingsUS) != 2 || wire.PingsUS[0] != 1000 || wire.PingsUS[1] != 3000 {
		t.Fatalf("spooled pings = %v", wire.PingsUS)
	}
	if wire.SeriesKey != "series-key" || wire.Sent != 3 || wire.Received != 2 {
		t.Fatalf("spooled round = %+v", wire)
	}
}

func mustTime(t *testing.T) (v time.Time) {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, "2026-01-01T12:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

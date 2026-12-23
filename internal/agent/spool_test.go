package agent

import (
	"context"
	"testing"
	"time"
)

func TestSpoolPersistsBoundedFIFO(t *testing.T) {
	dir := t.TempDir()
	sp, err := openSpool(dir)
	if err != nil {
		t.Fatal(err)
	}
	sp.maxRows = 3
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, payload := range []string{"one", "two", "three", "four"} {
		if err := sp.add(ctx, payload, base.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatalf("add %d: %v", i, err)
		}
	}
	if n, err := sp.count(ctx); err != nil || n != 3 {
		t.Fatalf("count = %d, err=%v; expected bounded 3", n, err)
	}
	items, err := sp.pending(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || items[0].Payload != "two" || items[2].Payload != "four" {
		t.Fatalf("unexpected retained entries: %+v", items)
	}
	limited, err := sp.pending(ctx, 2)
	if err != nil || len(limited) != 2 || limited[0].Payload != "two" {
		t.Fatalf("pending limit not FIFO: %+v err=%v", limited, err)
	}
	if err := sp.remove(ctx, []int64{items[0].ID}); err != nil {
		t.Fatal(err)
	}
	if n, _ := sp.count(ctx); n != 2 {
		t.Fatalf("count after remove = %d", n)
	}
	if err := sp.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen the same state directory: unacknowledged results survive restart.
	sp2, err := openSpool(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer sp2.Close()
	remaining, err := sp2.pending(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 2 || remaining[0].Payload != "three" || remaining[1].Payload != "four" {
		t.Fatalf("spool did not persist across reopen: %+v", remaining)
	}
}

func TestSpoolEmptyRemoveIsNoop(t *testing.T) {
	sp, err := openSpool(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	if err := sp.remove(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	items, err := sp.pending(context.Background(), 10)
	if err != nil || len(items) != 0 {
		t.Fatalf("empty spool pending = %+v err=%v", items, err)
	}
}

func TestSpoolTrimmingPreservesInFlightBatch(t *testing.T) {
	sp, err := openSpool(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	sp.maxRows = 3
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, payload := range []string{"one", "two", "three"} {
		if err := sp.add(ctx, payload, base.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	batch, err := sp.pendingProtected(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch) != 2 || batch[0].Payload != "one" || batch[1].Payload != "two" {
		t.Fatalf("unexpected protected batch: %+v", batch)
	}
	// Even though the protected rows are the oldest, overflow trimming must
	// discard newer unprotected rows instead.
	if err := sp.add(ctx, "four", base.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := sp.add(ctx, "five", base.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	items, err := sp.pending(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || items[0].Payload != "one" || items[1].Payload != "two" || items[2].Payload != "five" {
		t.Fatalf("protected batch was trimmed: %+v", items)
	}
	ids := make([]int64, 0, len(batch))
	for _, item := range batch {
		ids = append(ids, item.ID)
	}
	sp.release(ids)
	if err := sp.add(ctx, "six", base.Add(6*time.Second)); err != nil {
		t.Fatal(err)
	}
	items, err = sp.pending(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || items[0].Payload != "two" || items[1].Payload != "five" || items[2].Payload != "six" {
		t.Fatalf("unexpected post-release FIFO trim: %+v", items)
	}
}

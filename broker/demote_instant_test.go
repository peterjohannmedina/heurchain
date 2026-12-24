package main

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestRankScanScoresEqualInstantsEqually(t *testing.T) {
	withRates(t, nil, 0.5)
	ctx := context.Background()
	rdb := newTestRedis(t)
	// A single instant in two formats. Include enough IDs to span scan pages.
	at := time.Now().UTC().Add(-time.Hour)
	for i := 0; i < 205; i++ {
		id := fmt.Sprintf("doc-%03d", i)
		stamp := at
		if i%2 != 0 {
			stamp = at.In(time.FixedZone("offset", 3600))
		}
		if err := rdb.HSet(ctx, vecKey("t1", id), "created_at", stamp.Format(time.RFC3339Nano), "embedding", "[1,0]").Err(); err != nil {
			t.Fatal(err)
		}
		if err := rdb.SAdd(ctx, vecSetKey("t1"), id).Err(); err != nil {
			t.Fatal(err)
		}
	}
	h, n, err := scanActivations(ctx, rdb, "t1", 205)
	if err != nil || n.dated != 205 || len(h) != 205 {
		t.Fatalf("scan: %v, count %+v, retained %d", err, n, len(h))
	}
	for _, c := range h {
		if c.activation != h[0].activation {
			t.Fatalf("same creation time scored differently: %v vs %v", c.activation, h[0].activation)
		}
	}
}

func TestRankScanOrdersDatesBeyondDurationRange(t *testing.T) {
	withRates(t, nil, 0.5)
	ctx := context.Background()
	rdb := newTestRedis(t)
	for id, at := range map[string]string{"a-newer": "1500-01-01T00:00:00Z", "z-older": "0001-01-01T00:00:00Z"} {
		if err := storeVec(ctx, rdb, "t1", storedVector{ID: id, CreatedAt: at, CreatedAtState: "known", Embedding: []float32{1, 0}}); err != nil {
			t.Fatal(err)
		}
	}
	h, n, err := scanActivations(ctx, rdb, "t1", 1)
	if err != nil || n.dated != 2 || len(h) != 1 || h[0].docID != "z-older" {
		t.Fatalf("got %v count %+v err %v, want older record", h, n, err)
	}
}

func TestActivationAgeFractionAndFuture(t *testing.T) {
	now := time.Unix(1700000000, 125000000)
	if age := activationAgeSeconds(now, now.Add(-250*time.Millisecond)); age != 0.25 {
		t.Fatalf("age=%v", age)
	}
	if age := activationAgeSeconds(now, now.Add(time.Hour)); age != 0 {
		t.Fatalf("future age=%v", age)
	}
}

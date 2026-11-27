package worker

import (
	"context"
	"fmt"
	"testing"
)

// Review 2026-11-27 item 3, against a real Postgres (skips without
// SLICER_TEST_DATABASE_URL, like the lease tests): replaying the SAME file
// twice releases each eligible person once; the daily_max bound holds across
// replays; Gmail and non-held rows never move; shadow writes nothing.
func TestUnparkReplay_Integration(t *testing.T) {
	const schema = "unpark_it"
	bootstrapSchema(t, schema)
	db := leaseTestDB(t, schema)
	defer db.Close()
	ctx := context.Background()
	for _, q := range []string{
		`CREATE TABLE partner_clean_queue (id UUID PRIMARY KEY, batch_id UUID, dataset_id UUID, partner_id UUID,
			vertical TEXT NOT NULL, email TEXT NOT NULL, email_md5 TEXT NOT NULL, isp_family TEXT, extra_metadata JSONB,
			status TEXT NOT NULL DEFAULT 'pending_eo', eo_result TEXT, last_pushed_at TIMESTAMPTZ, push_count INT NOT NULL DEFAULT 0,
			UNIQUE (vertical, email_md5))`,
		`CREATE TABLE agent_lane_modes (org_id UUID, lane TEXT, mode TEXT, PRIMARY KEY (org_id, lane))`,
		`CREATE TABLE partner_repush_unpark_policy (org_id UUID PRIMARY KEY, daily_max INT NOT NULL CHECK (daily_max >= 0),
			updated_by TEXT NOT NULL DEFAULT 'seed', reason TEXT NOT NULL DEFAULT '', updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW())`,
		`CREATE TABLE partner_repush_unpark_daily (day DATE PRIMARY KEY, released INT NOT NULL DEFAULT 0 CHECK (released >= 0),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW())`,
		`INSERT INTO partner_repush_unpark_policy (org_id, daily_max) VALUES ('00000000-0000-0000-0000-000000000001', 4)`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// 6 eligible held people, 1 held Gmail, 1 already mailed, 1 held WITH an EO result.
	var recs []partnerRawRecord
	seed := func(email, md5, fam, status, eo string) {
		var eov interface{}
		if eo != "" {
			eov = eo
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO partner_clean_queue (id, vertical, email, email_md5, isp_family, status, eo_result)
			VALUES (gen_random_uuid(), 'lane_a', $1, $2, $3, $4, $5)`, email, md5, fam, status, eov); err != nil {
			t.Fatal(err)
		}
		recs = append(recs, partnerRawRecord{Email: email, MD5: md5, ISPFamily: fam})
	}
	for i := 0; i < 6; i++ {
		seed(fmt.Sprintf("p%d@example.com", i), fmt.Sprintf("m%d", i), "other", "held", "")
	}
	seed("g@gmail.com", "mg", "gmail", "held", "")
	seed("done@example.com", "md", "other", "mailed", "Verified")
	seed("eo@example.com", "me", "other", "held", "Invalid")

	ps := NewPartnerSlicer(db, nil, "test-bucket", nil, PartnerSlicerConfig{})
	count := func(where string) int {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM partner_clean_queue WHERE `+where).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	released := func() int {
		var n int
		db.QueryRowContext(ctx, `SELECT COALESCE(SUM(released), 0) FROM partner_repush_unpark_daily`).Scan(&n)
		return n
	}
	push := func() {
		ResetLaneModeCache()
		if _, err := ps.bulkInsertSurvivors(ctx, slicerTestBatch("pending_eo"), recs); err != nil {
			t.Fatal(err)
		}
	}

	// Shadow: the file is pushed, nothing is released, no counter row written.
	if _, err := db.ExecContext(ctx, `INSERT INTO agent_lane_modes VALUES ('00000000-0000-0000-0000-000000000001', 'repush_unpark', 'shadow')`); err != nil {
		t.Fatal(err)
	}
	push()
	if n := count(`status = 'pending_eo'`); n != 0 || released() != 0 || count(`push_count = 1`) != 9 {
		t.Fatalf("shadow must write nothing beyond the re-push stamp: pending_eo=%d released=%d", n, released())
	}
	var dayRows int
	db.QueryRowContext(ctx, `SELECT COUNT(*) FROM partner_repush_unpark_daily`).Scan(&dayRows)
	if dayRows != 0 {
		t.Fatal("shadow must not even create the day counter")
	}

	// Live, daily_max 4: first push releases 4 of the 6 eligible.
	if _, err := db.ExecContext(ctx, `UPDATE agent_lane_modes SET mode = 'live'`); err != nil {
		t.Fatal(err)
	}
	push()
	if n := count(`status = 'pending_eo'`); n != 4 || released() != 4 {
		t.Fatalf("first live push: pending_eo=%d released=%d, want 4/4", n, released())
	}
	// Replay the SAME file: the budget is spent, nothing more moves.
	push()
	if n := count(`status = 'pending_eo'`); n != 4 || released() != 4 {
		t.Fatalf("replay must not exceed daily_max: pending_eo=%d released=%d", n, released())
	}
	// Raise the budget; replay twice more: the remaining 2 move ONCE, the counter
	// counts each person once.
	db.ExecContext(ctx, `UPDATE partner_repush_unpark_policy SET daily_max = 100`)
	push()
	push()
	if n := count(`status = 'pending_eo'`); n != 6 || released() != 6 {
		t.Fatalf("each eligible person released once: pending_eo=%d released=%d, want 6/6", n, released())
	}
	if count(`email = 'g@gmail.com' AND status = 'held'`) != 1 || count(`email = 'eo@example.com' AND status = 'held'`) != 1 ||
		count(`email = 'done@example.com' AND status = 'ready'`) != 1 {
		t.Fatal("Gmail and EO-resulted rows stay held; the mailed+Verified row is revived to ready by the ORIGINAL clause only")
	}
}

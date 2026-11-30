package controllers

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestReviewAccountsCannotReachTownHall(t *testing.T) {
	db := communityTestDB(t)
	ctx := context.Background()
	review, normal := uuid.NewString(), uuid.NewString()
	for _, id := range []string{review, normal} {
		if _, err := db.Exec(ctx, `INSERT INTO provider_organizations(id,business_name,verification_status) VALUES($1,'Shop','approved')`, id); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err := reviewAccountHallBlock(ctx, tx, review); err != nil {
		t.Fatal("older databases without the column must keep working", err)
	}
	if _, err := tx.Exec(ctx, `ALTER TABLE provider_organizations ADD COLUMN is_review_account boolean NOT NULL DEFAULT false; UPDATE provider_organizations SET is_review_account=true WHERE id='`+review+`'`); err != nil {
		t.Fatal(err)
	}
	if err := reviewAccountHallBlock(ctx, tx, review); err == nil || !strings.Contains(err.Error(), "test account") {
		t.Fatal("a review account must be stopped", err)
	}
	if err := reviewAccountHallBlock(ctx, tx, normal); err != nil {
		t.Fatal("real providers are not affected", err)
	}
	if err := paidHallProvider(ctx, tx, review); err == nil || !strings.Contains(err.Error(), "test account") {
		t.Fatal("applying to Town Hall is blocked for review accounts", err)
	}
}

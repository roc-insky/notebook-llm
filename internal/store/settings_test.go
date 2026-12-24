package store_test

import (
	"context"
	"testing"
)

func TestSettingMissingReturnsNotOK(t *testing.T) {
	db := openTestDB(t)
	v, ok, err := db.Setting(context.Background(), "upload")
	if err != nil || ok || v != "" {
		t.Fatalf("Setting missing = %q, %v, %v", v, ok, err)
	}
}

func TestSettingRoundTripAndUpsert(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	if err := db.SetSetting(ctx, "upload", `{"extensions":["pdf"],"maxBytes":1048576}`); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	v, ok, err := db.Setting(ctx, "upload")
	if err != nil || !ok || v != `{"extensions":["pdf"],"maxBytes":1048576}` {
		t.Fatalf("Setting = %q, %v, %v", v, ok, err)
	}
	if err := db.SetSetting(ctx, "upload", `{"extensions":[],"maxBytes":104857600}`); err != nil {
		t.Fatalf("SetSetting overwrite: %v", err)
	}
	v, _, _ = db.Setting(ctx, "upload")
	if v != `{"extensions":[],"maxBytes":104857600}` {
		t.Fatalf("Setting after overwrite = %q", v)
	}
}

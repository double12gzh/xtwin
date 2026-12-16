package store

import (
	"context"
	"testing"
)

func TestCardSessionStoreLifecycle(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	// 1. Upsert new session.
	s1, err := st.UpsertCardSession(ctx, CardSession{
		Channel:        "dingtalk",
		CorrelationKey: "release:api-gateway:dev",
		CardID:         "biz_001",
		SurfaceID:      "surf_1",
		Target:         "cid_grp_a",
		Status:         "processing",
		Title:          "Release #R1",
		MetadataJSON:   `{"release_id":"R1","version":"v1.0.0"}`,
	})
	if err != nil {
		t.Fatalf("UpsertCardSession failed: %v", err)
	}
	if s1.ID == "" || s1.CardID != "biz_001" || s1.Status != "processing" {
		t.Fatalf("unexpected s1: %+v", s1)
	}

	// 2. Lookup by correlation_key and card_id.
	gotCorr, ok, err := st.GetCardSessionByCorrelation(ctx, "DingTalk", "release:api-gateway:dev")
	if err != nil || !ok || gotCorr.ID != s1.ID {
		t.Fatalf("GetCardSessionByCorrelation failed: ok=%v err=%v got=%+v", ok, err, gotCorr)
	}
	gotCard, ok, err := st.GetCardSessionByCardID(ctx, "dingtalk", "biz_001")
	if err != nil || !ok || gotCard.CorrelationKey != "release:api-gateway:dev" {
		t.Fatalf("GetCardSessionByCardID failed: ok=%v err=%v got=%+v", ok, err, gotCard)
	}

	// 3. Upsert same correlation_key updates existing row preserving omitted fields.
	s2, err := st.UpsertCardSession(ctx, CardSession{
		Channel:        "dingtalk",
		CorrelationKey: "release:api-gateway:dev",
		Status:         "inputting",
	})
	if err != nil {
		t.Fatalf("UpsertCardSession update failed: %v", err)
	}
	if s2.ID != s1.ID || s2.CardID != "biz_001" || s2.Status != "inputting" || s2.Title != "Release #R1" {
		t.Fatalf("unexpected updated session: %+v", s2)
	}

	// 4. Add a second session with empty card_id (webhook tracking) and test ListCardSessions filters.
	_, err = st.UpsertCardSession(ctx, CardSession{
		Channel:        "dingtalk",
		CorrelationKey: "batch:R2",
		Target:         "grp_ops",
		Status:         "finish",
		MetadataJSON:   `{"release_id":"R2"}`,
	})
	if err != nil {
		t.Fatalf("UpsertCardSession R2 failed: %v", err)
	}
	byPrefix, err := st.ListCardSessions(ctx, "dingtalk", "", "release:", 10)
	if err != nil || len(byPrefix) != 1 || byPrefix[0].CorrelationKey != "release:api-gateway:dev" {
		t.Fatalf("ListCardSessions prefix failed: len=%d err=%v items=%+v", len(byPrefix), err, byPrefix)
	}
	byStatus, err := st.ListCardSessions(ctx, "dingtalk", "finish", "", 10)
	if err != nil || len(byStatus) != 1 || byStatus[0].CorrelationKey != "batch:R2" {
		t.Fatalf("ListCardSessions status failed: len=%d err=%v items=%+v", len(byStatus), err, byStatus)
	}

	// 5. UpdateCardSessionStatus by card_id.
	closed, found, err := st.UpdateCardSessionStatus(ctx, "dingtalk", "biz_001", "finish", "Done", `{"release_id":"R1","final":true}`)
	if err != nil || !found || closed.Status != "finish" || closed.Title != "Done" {
		t.Fatalf("UpdateCardSessionStatus failed: found=%v err=%v closed=%+v", found, err, closed)
	}
}

func TestQueryCardSessionsMetadataAndOpenOnly(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	_, err = st.UpsertCardSession(ctx, CardSession{
		Channel:        "dingtalk",
		CorrelationKey: "batch:R1",
		Status:         "finish",
		MetadataJSON:   `{"env_id":"test","service":"sample-service","final":true}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.UpsertCardSession(ctx, CardSession{
		Channel:        "dingtalk",
		CorrelationKey: "batch:R2",
		Status:         "processing",
		MetadataJSON:   `{"env_id":"test","service":"sample-service","final":false}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.UpsertCardSession(ctx, CardSession{
		Channel:        "dingtalk",
		CorrelationKey: "batch:R3",
		Status:         "processing",
		MetadataJSON:   `{"env_id":"dev","service":"sample-service","final":false}`,
	})
	if err != nil {
		t.Fatal(err)
	}

	openTest, err := st.QueryCardSessions(ctx, CardSessionFilter{
		Channel:    "dingtalk",
		Prefix:     "batch:",
		OpenOnly:   true,
		MetaEquals: map[string]string{"env_id": "test", "service": "sample-service"},
		Limit:      10,
	})
	if err != nil || len(openTest) != 1 || openTest[0].CorrelationKey != "batch:R2" {
		t.Fatalf("expected only batch:R2 for open test query, got len=%d err=%v items=%+v", len(openTest), err, openTest)
	}

	boolQuery, err := st.QueryCardSessions(ctx, CardSessionFilter{
		Channel:    "dingtalk",
		MetaEquals: map[string]string{"final": "true"},
		Limit:      10,
	})
	if err != nil || len(boolQuery) != 1 || boolQuery[0].CorrelationKey != "batch:R1" {
		t.Fatalf("expected batch:R1 for final=true query, got len=%d err=%v items=%+v", len(boolQuery), err, boolQuery)
	}

	if _, err := st.QueryCardSessions(ctx, CardSessionFilter{
		Channel:    "dingtalk",
		MetaEquals: map[string]string{"bad key!": "x"},
	}); err == nil {
		t.Fatalf("expected invalid metadata key to fail validation")
	}
}

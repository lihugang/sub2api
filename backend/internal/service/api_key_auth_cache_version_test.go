package service

import (
	"context"
	"testing"
)

func TestAPIKeyService_RejectsV10AuthSnapshotWithoutModelAllowlist(t *testing.T) {
	groupID := int64(9)
	svc := &APIKeyService{}

	apiKey, ok, err := svc.applyAuthCacheEntry("k-legacy-models-list", &APIKeyAuthCacheEntry{
		Snapshot: &APIKeyAuthSnapshot{
			Version:  10,
			APIKeyID: 1,
			UserID:   2,
			GroupID:  &groupID,
			Status:   StatusActive,
			User: APIKeyAuthUserSnapshot{
				ID:          2,
				Status:      StatusActive,
				Role:        RoleUser,
				Balance:     10,
				Concurrency: 3,
			},
			Group: &APIKeyAuthGroupSnapshot{
				ID:               groupID,
				Name:             "openai",
				Platform:         PlatformOpenAI,
				Status:           StatusActive,
				SubscriptionType: SubscriptionTypeStandard,
				RateMultiplier:   1,
			},
		},
	})

	if err != nil {
		t.Fatalf("expected stale snapshot to be ignored without error, got %v", err)
	}
	if ok {
		t.Fatalf("expected v10 auth snapshot to be rejected after model_allowlist was added")
	}
	if apiKey != nil {
		t.Fatalf("expected no API key from stale snapshot, got %#v", apiKey)
	}
}

func TestAPIKeyService_RejectsV15AuthSnapshotWithoutReasoningEffortPolicy(t *testing.T) {
	svc := &APIKeyService{}

	apiKey, ok, err := svc.applyAuthCacheEntry("k-legacy-reasoning-mappings", &APIKeyAuthCacheEntry{
		Snapshot: &APIKeyAuthSnapshot{Version: 15},
	})

	if err != nil {
		t.Fatalf("expected stale snapshot to be ignored without error, got %v", err)
	}
	if ok {
		t.Fatal("expected v15 auth snapshot to be rejected after reasoning effort policy was added")
	}
	if apiKey != nil {
		t.Fatalf("expected no API key from stale snapshot, got %#v", apiKey)
	}
}

func TestAPIKeyService_RejectsV28AuthSnapshotAndPreservesOpenRouterFieldsInV29(t *testing.T) {
	svc := &APIKeyService{}

	apiKey, ok, err := svc.applyAuthCacheEntry("k-v28-stale", &APIKeyAuthCacheEntry{
		Snapshot: &APIKeyAuthSnapshot{Version: 28},
	})
	if err != nil {
		t.Fatalf("expected stale v28 snapshot to be ignored without error, got %v", err)
	}
	if ok || apiKey != nil {
		t.Fatalf("expected v28 auth snapshot to be rejected after OpenRouter fields were added")
	}

	src := &APIKey{
		ID:                         11,
		UserID:                     22,
		Key:                        "sk-or-v29",
		Name:                       "OR Key",
		Status:                     StatusActive,
		OpenRouterCompat:           true,
		OpenRouterSchemaMaxRetries: 4,
		User: &User{
			ID:     22,
			Status: StatusActive,
			Role:   RoleUser,
		},
	}
	snap := svc.snapshotFromAPIKey(context.Background(), src)
	if snap == nil {
		t.Fatal("expected non-nil snapshot")
	}
	if snap.Version != 29 {
		t.Fatalf("expected snapshot version 29, got %d", snap.Version)
	}
	restored, used, err := svc.applyAuthCacheEntry("sk-or-v29", &APIKeyAuthCacheEntry{Snapshot: snap})
	if err != nil || !used || restored == nil {
		t.Fatalf("expected v29 snapshot roundtrip success, got used=%v err=%v", used, err)
	}
	if !restored.OpenRouterCompat || restored.OpenRouterSchemaMaxRetries != 4 {
		t.Fatalf("expected OpenRouter fields preserved, got compat=%v retries=%d", restored.OpenRouterCompat, restored.OpenRouterSchemaMaxRetries)
	}
}

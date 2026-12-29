package ratelimit

import (
	"context"
	"testing"
	"time"
)

func TestCredentialAndSourceBucketsExhaustIndependently(t *testing.T) {
	service := New(Config{Window: time.Minute, Limits: map[Class]int{
		Authenticated: 2, Unauthenticated: 2,
	}})
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	first, err := service.Check(context.Background(), "token-a", "10.0.0.1", Authenticated)
	if err != nil || !first.Allowed || first.Remaining != 1 {
		t.Fatalf("first = %+v, %v", first, err)
	}
	second, err := service.Check(context.Background(), "token-a", "10.0.0.1", Authenticated)
	if err != nil || !second.Allowed || second.Remaining != 0 {
		t.Fatalf("second = %+v, %v", second, err)
	}
	exhausted, err := service.Check(context.Background(), "token-a", "10.0.0.1", Authenticated)
	if err != nil || exhausted.Allowed || exhausted.Used != 2 {
		t.Fatalf("exhausted = %+v, %v", exhausted, err)
	}
	other, err := service.Check(context.Background(), "token-b", "10.0.0.1", Authenticated)
	if err != nil || !other.Allowed {
		t.Fatalf("a second credential shared the credential bucket: %+v, %v", other, err)
	}
	now = now.Add(time.Minute)
	reset, err := service.Check(context.Background(), "token-a", "10.0.0.1", Authenticated)
	if err != nil || !reset.Allowed || reset.Used != 1 {
		t.Fatalf("reset = %+v, %v", reset, err)
	}
}

func TestUnauthenticatedSourceBucketIsShared(t *testing.T) {
	service := New(Config{Window: time.Minute, Limits: map[Class]int{Unauthenticated: 1}})
	first, _ := service.Check(context.Background(), "", "10.0.0.2", Unauthenticated)
	second, _ := service.Check(context.Background(), "", "10.0.0.2", Unauthenticated)
	if !first.Allowed || second.Allowed {
		t.Fatalf("source bucket decisions = %+v, %+v", first, second)
	}
}

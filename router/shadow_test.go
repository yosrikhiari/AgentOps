package router

import (
	"context"
	"testing"
	"time"
)

type fakeCompleter struct {
	score int
	err   error
}

func (f fakeCompleter) Complete(string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return "SCORE: " + string(rune('0'+f.score)), nil
}

func TestShadowPromotionDecision(t *testing.T) {
	promote, reason := shadowPromotionDecision(50, 4.5, 4.0, 0.01)
	if promote || reason == "" {
		t.Fatalf("n<100 must not promote: promote=%v reason=%q", promote, reason)
	}
	promote, reason = shadowPromotionDecision(120, 3.8, 4.2, 0.01)
	if promote {
		t.Fatalf("worse fast must not promote: %q", reason)
	}
	promote, reason = shadowPromotionDecision(120, 4.2, 4.2, 0.50)
	if promote {
		t.Fatalf("insignificant must not promote: %q", reason)
	}
	promote, reason = shadowPromotionDecision(120, 4.4, 4.1, 0.01)
	if !promote {
		t.Fatalf("clear win should promote: %q", reason)
	}
}

func TestMemShadowStore(t *testing.T) {
	s := &MemShadowStore{}
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := s.SaveShadow(ctx, ShadowResult{CreatedAt: time.Now(), TaskType: "code", QualityScore: 4, FastScore: 5}); err != nil {
			t.Fatal(err)
		}
	}
	list, err := s.ListShadow(ctx, 10)
	if err != nil || len(list) != 3 {
		t.Fatalf("list=%d err=%v", len(list), err)
	}
	stats, err := s.ShadowByTaskType(ctx)
	if err != nil || len(stats) != 1 {
		t.Fatalf("stats=%v err=%v", stats, err)
	}
	if stats[0].TaskType != "code" || stats[0].N != 3 {
		t.Fatalf("unexpected stat: %+v", stats[0])
	}
}

func TestMaybeShadowSamples(t *testing.T) {
	fast := &fakeBackend{name: "fast", text: "fast answer"}
	quality := &fakeBackend{name: "quality", text: "quality answer"}
	srv := NewServer("fast-m", "quality-m", fast)
	srv.Models = []ModelRef{{Model: "fast-m", Backend: fast, Tier: "fast"}, {Model: "quality-m", Backend: quality, Tier: "quality"}}
	store := &MemShadowStore{}
	srv.ShadowStore = store
	srv.ShadowRate = 1
	srv.ShadowCompleter = fakeCompleter{score: 4}
	srv.RequestTimeout = 2 * time.Second

	req := ChatRequest{Messages: []Message{{Role: "user", Content: "write code"}}}
	out := ChatResponse{Model: "quality-m", Tier: "quality", Text: "quality answer", Usage: Usage{TotalTokens: 10}}
	srv.maybeShadow(req, out, "t1", 100)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		list, _ := store.ListShadow(context.Background(), 10)
		if len(list) > 0 {
			if list[0].FastScore != 4 || list[0].QualityScore != 4 {
				t.Fatalf("unexpected scores: %+v", list[0])
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("shadow result not stored")
}

func TestShadowAutopromoteRoutesToFast(t *testing.T) {
	fast := &fakeBackend{name: "fast", text: "fast answer"}
	quality := &fakeBackend{name: "quality", text: "quality answer"}
	srv := NewServer("fast-m", "quality-m", fast)
	srv.Models = []ModelRef{{Model: "fast-m", Backend: fast, Tier: "fast"}, {Model: "quality-m", Backend: quality, Tier: "quality"}}
	store := &MemShadowStore{}
	ctx := context.Background()
	for i := 0; i < 120; i++ {
		_ = store.SaveShadow(ctx, ShadowResult{CreatedAt: time.Now(), TaskType: "code", QualityScore: 4, FastScore: 5, QualityMS: 100, FastMS: 40})
	}
	srv.ShadowStore = store
	srv.ShadowAutopromote = true

	out, err := srv.Complete(context.Background(), ChatRequest{Messages: []Message{{Role: "user", Content: "write go code to parse json"}}}, nil)
	if err != nil {
		t.Fatalf("HandleChat: %v", err)
	}
	if out.Tier != "fast" {
		t.Fatalf("expected fast tier after promotion, got tier=%q model=%q reason=%q", out.Tier, out.Model, out.Reason)
	}
	if quality.calls != 0 {
		t.Fatalf("quality backend should not be called, got %d", quality.calls)
	}
	if fast.calls == 0 {
		t.Fatal("fast backend should be called")
	}
}

func TestShadowAutopromoteRespectsExplicitModel(t *testing.T) {
	fast := &fakeBackend{name: "fast", text: "fast answer"}
	quality := &fakeBackend{name: "quality", text: "quality answer"}
	srv := NewServer("fast-m", "quality-m", fast)
	srv.Models = []ModelRef{{Model: "fast-m", Backend: fast, Tier: "fast"}, {Model: "quality-m", Backend: quality, Tier: "quality"}}
	store := &MemShadowStore{}
	ctx := context.Background()
	for i := 0; i < 120; i++ {
		_ = store.SaveShadow(ctx, ShadowResult{CreatedAt: time.Now(), TaskType: "code", QualityScore: 4, FastScore: 5, QualityMS: 100, FastMS: 40})
	}
	srv.ShadowStore = store
	srv.ShadowAutopromote = true

	out, err := srv.Complete(context.Background(), ChatRequest{Model: "quality-m", Messages: []Message{{Role: "user", Content: "write go code to parse json"}}}, nil)
	if err != nil {
		t.Fatalf("HandleChat: %v", err)
	}
	if out.Tier != "quality" {
		t.Fatalf("explicit quality model should not be autopromoted, got tier=%q reason=%q", out.Tier, out.Reason)
	}
	if quality.calls == 0 {
		t.Fatal("quality backend should be called for explicit model")
	}
}

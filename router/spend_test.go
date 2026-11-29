package router

import (
	"context"
	"testing"
)

func TestSpendFor(t *testing.T) {
	prices := DefaultPrices()
	// Ollama model = free
	if got := SpendFor("qwen2.5:3b-instruct", 1000, 1000, prices); got != 0 {
		t.Fatalf("ollama spend: got %f, want 0", got)
	}
	// Cloud model = paid
	got := SpendFor("openai/gpt-oss-20b", 1000, 1000, prices)
	if got <= 0 {
		t.Fatalf("cloud spend: got %f, want >0", got)
	}
	// Unknown model = free (default)
	if got := SpendFor("unknown-model", 1000, 1000, prices); got != 0 {
		t.Fatalf("unknown spend: got %f, want 0", got)
	}
}

func TestMemKeyStore_AddSpend(t *testing.T) {
	m := NewMemKeyStore()
	secret := m.Create("test", 0, 0)
	hash := HashSecret(secret)
	k, _ := m.Lookup(context.Background(), hash)
	if err := m.AddSpend(context.Background(), k.ID, 1.50); err != nil {
		t.Fatal(err)
	}
	k2, _ := m.Lookup(context.Background(), hash)
	if k2.SpendUSD != 1.50 {
		t.Fatalf("spend: got %f, want 1.50", k2.SpendUSD)
	}
}

func TestPriceFor(t *testing.T) {
	prices := DefaultPrices()
	p := PriceFor("qwen2.5:3b-instruct", prices)
	if p.PricePer1kIn != 0 {
		t.Fatalf("price: got %f, want 0", p.PricePer1kIn)
	}
	p2 := PriceFor("nonexistent", prices)
	if p2.PricePer1kIn != 0 {
		t.Fatalf("default price: got %f, want 0", p2.PricePer1kIn)
	}
}

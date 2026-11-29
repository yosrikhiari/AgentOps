package mcp

import (
	"os"
	"path/filepath"
	"testing"
)

func TestComputeToolPins(t *testing.T) {
	s := NewServer(nil)
	pins := ComputeToolPins(s)
	if len(pins) != 5 {
		t.Fatalf("expected 5 pins, got %d", len(pins))
	}
	for _, p := range pins {
		if p.Name == "" || p.Hash == "" {
			t.Fatalf("empty pin: %+v", p)
		}
		if len(p.Hash) != 64 {
			t.Fatalf("bad hash length: %d", len(p.Hash))
		}
	}
}

func TestVerifyToolPins(t *testing.T) {
	s := NewServer(nil)
	pins := ComputeToolPins(s)
	if err := VerifyToolPins(s, pins); err != nil {
		t.Fatalf("verify failed: %v", err)
	}
	// Tamper: change a pin hash
	pins[0].Hash = "0000000000000000000000000000000000000000000000000000000000000000"
	if err := VerifyToolPins(s, pins); err == nil {
		t.Fatal("expected mismatch error")
	}
}

func TestSaveLoadToolPins(t *testing.T) {
	s := NewServer(nil)
	pins := ComputeToolPins(s)
	tmp := filepath.Join(os.TempDir(), "mcp-pins-test.json")
	defer os.Remove(tmp)
	if err := SaveToolPins(tmp, pins); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadToolPins(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != len(pins) {
		t.Fatalf("loaded %d, want %d", len(loaded), len(pins))
	}
	if err := VerifyToolPins(s, loaded); err != nil {
		t.Fatalf("verify loaded: %v", err)
	}
}

package router

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"
)

func withCaptureKey(t *testing.T) {
	t.Helper()
	k, err := GenerateCaptureKey()
	if err != nil {
		t.Fatal(err)
	}
	os.Setenv("CAPTURE_KEY", k)
	t.Cleanup(func() { os.Unsetenv("CAPTURE_KEY") })
}

func TestEncryptDecryptCapture(t *testing.T) {
	withCaptureKey(t)
	plaintext := "Hello, this is a secret prompt!"
	ct, nonce, err := EncryptCapture(plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if len(ct) == 0 || len(nonce) == 0 {
		t.Fatal("empty ciphertext or nonce")
	}
	decrypted, err := DecryptCapture(ct, nonce)
	if err != nil {
		t.Fatal(err)
	}
	if decrypted != plaintext {
		t.Fatalf("round-trip failed: got %q, want %q", decrypted, plaintext)
	}
}

func TestEncryptCaptureNoKey(t *testing.T) {
	os.Unsetenv("CAPTURE_KEY")
	if _, _, err := EncryptCapture("test"); err == nil {
		t.Fatal("expected error without key")
	}
}

func TestDecryptCaptureNoKey(t *testing.T) {
	os.Unsetenv("CAPTURE_KEY")
	if _, err := DecryptCapture([]byte("test"), []byte("nonce")); err == nil {
		t.Fatal("expected error without key")
	}
}

func TestGenerateCaptureKey(t *testing.T) {
	withCaptureKey(t)
	ct, nonce, err := EncryptCapture("test")
	if err != nil {
		t.Fatal(err)
	}
	dec, err := DecryptCapture(ct, nonce)
	if err != nil {
		t.Fatal(err)
	}
	if dec != "test" {
		t.Fatalf("got %q, want %q", dec, "test")
	}
}

// One payload, one nonce: the answer must round-trip with the prompt and the
// nonce must never be reused between two seals.
func TestEncryptJSONRoundTrip(t *testing.T) {
	withCaptureKey(t)
	in := capturePayload{Prompt: "question", Answer: "answer"}
	ct, nonce, err := EncryptJSON(in)
	if err != nil {
		t.Fatal(err)
	}
	var out capturePayload
	if err := DecryptJSON(ct, nonce, &out); err != nil {
		t.Fatal(err)
	}
	if out != in {
		t.Fatalf("got %+v, want %+v", out, in)
	}

	_, nonce2, err := EncryptJSON(in)
	if err != nil {
		t.Fatal(err)
	}
	if string(nonce) == string(nonce2) {
		t.Fatal("two seals reused the same nonce")
	}
}

func TestCapturePromptRendersMessages(t *testing.T) {
	req := ChatRequest{Messages: []Message{
		{Role: "system", Content: "be brief"},
		{Role: "user", Content: "hello"},
	}}
	got := capturePrompt(req)
	want := "system: be brief\nuser: hello\n"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if p := capturePrompt(ChatRequest{Prompt: "just a prompt"}); p != "just a prompt" {
		t.Fatalf("prompt-only capture got %q", p)
	}
}

// fakeCaptureStore records what the charge worker hands it.
type fakeCaptureStore struct {
	mu    sync.Mutex
	saved []Capture
	days  int
}

func (f *fakeCaptureStore) Save(ctx context.Context, c Capture, days int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saved = append(f.saved, c)
	f.days = days
	return nil
}
func (f *fakeCaptureStore) List(ctx context.Context, keyID int, limit int) ([]Capture, error) {
	return nil, nil
}
func (f *fakeCaptureStore) PurgeExpired(ctx context.Context) (int64, error) { return 0, nil }

func TestChargeAfterCapturesWhenEnabled(t *testing.T) {
	withCaptureKey(t)
	srv := NewServer("fast", "quality", nil)
	ks := NewMemKeyStore()
	secret := ks.Create("alice", 0, 0)
	key, err := ks.Lookup(context.Background(), HashSecret(secret))
	if err != nil {
		t.Fatal(err)
	}
	key.CaptureEnabled = true
	key.CaptureRetentionDays = 7
	srv.Keys = ks
	store := &fakeCaptureStore{}
	srv.Captures = store

	out := ChatResponse{Model: "m", Text: "the answer", Usage: Usage{TotalTokens: 3}}
	srv.chargeAfter(&key, out, ChatRequest{Prompt: "the question"}, "trace-1")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		store.mu.Lock()
		n := len(store.saved)
		store.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.saved) != 1 {
		t.Fatalf("expected 1 capture, got %d", len(store.saved))
	}
	got := store.saved[0]
	if got.Prompt != "the question" || got.Answer != "the answer" || got.TraceID != "trace-1" {
		t.Fatalf("unexpected capture: %+v", got)
	}
	if store.days != 7 {
		t.Fatalf("retention days = %d, want 7", store.days)
	}
}

func TestChargeAfterSkipsCaptureWhenDisabled(t *testing.T) {
	withCaptureKey(t)
	srv := NewServer("fast", "quality", nil)
	ks := NewMemKeyStore()
	secret := ks.Create("alice", 0, 0)
	key, err := ks.Lookup(context.Background(), HashSecret(secret))
	if err != nil {
		t.Fatal(err)
	}
	srv.Keys = ks
	store := &fakeCaptureStore{}
	srv.Captures = store

	srv.chargeAfter(&key, ChatResponse{Model: "m", Text: "a"}, ChatRequest{Prompt: "q"}, "t")
	time.Sleep(100 * time.Millisecond)
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.saved) != 0 {
		t.Fatalf("capture should be off by default, got %d", len(store.saved))
	}
}

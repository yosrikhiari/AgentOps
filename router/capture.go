package router

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// captureKey returns the AES-256 key from the environment (CAPTURE_KEY).
// The key must be 32 bytes (base64-encoded). Returns nil if not configured.
func captureKey() []byte {
	raw := os.Getenv("CAPTURE_KEY")
	if raw == "" {
		return nil
	}
	key, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(key) != 32 {
		return nil
	}
	return key
}

// seal encrypts plaintext with AES-256-GCM under a fresh random nonce.
// Every call returns its own nonce; a nonce is never shared between two seals.
func seal(plaintext []byte) (ciphertext, nonce []byte, err error) {
	key := captureKey()
	if key == nil {
		return nil, nil, errors.New("CAPTURE_KEY not configured or invalid (need 32-byte base64 key)")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, nil, err
	}
	return gcm.Seal(nil, nonce, plaintext, nil), nonce, nil
}

// open decrypts ciphertext using AES-256-GCM.
func open(ciphertext, nonce []byte) ([]byte, error) {
	key := captureKey()
	if key == nil {
		return nil, errors.New("CAPTURE_KEY not configured or invalid")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(nonce) != gcm.NonceSize() {
		return nil, fmt.Errorf("invalid nonce length %d", len(nonce))
	}
	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, fmt.Errorf("decryption failed: %w", err)
	}
	return plaintext, nil
}

// EncryptCapture encrypts plaintext using AES-256-GCM. Returns ciphertext and nonce.
func EncryptCapture(plaintext string) ([]byte, []byte, error) {
	return seal([]byte(plaintext))
}

// DecryptCapture decrypts ciphertext using AES-256-GCM.
func DecryptCapture(ciphertext, nonce []byte) (string, error) {
	plaintext, err := open(ciphertext, nonce)
	if err != nil {
		return "", err
	}
	return string(plaintext), nil
}

// capturePayload is what actually gets sealed: prompt and answer together in one
// plaintext so the row carries exactly one nonce.
type capturePayload struct {
	Prompt string `json:"prompt"`
	Answer string `json:"answer"`
}

// EncryptJSON marshals v to JSON and seals it. One call, one nonce.
func EncryptJSON(v any) (ciphertext, nonce []byte, err error) {
	plaintext, err := json.Marshal(v)
	if err != nil {
		return nil, nil, err
	}
	return seal(plaintext)
}

// DecryptJSON opens ciphertext and unmarshals the JSON into v.
func DecryptJSON(ciphertext, nonce []byte, v any) error {
	plaintext, err := open(ciphertext, nonce)
	if err != nil {
		return err
	}
	return json.Unmarshal(plaintext, v)
}

// GenerateCaptureKey creates a new 32-byte key and returns it base64-encoded.
func GenerateCaptureKey() (string, error) {
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(key), nil
}

// Capture is one stored prompt/answer pair, decrypted for the console.
type Capture struct {
	ID        int       `json:"id"`
	KeyID     int       `json:"key_id"`
	TraceID   string    `json:"trace_id"`
	Model     string    `json:"model"`
	Prompt    string    `json:"prompt"`
	Answer    string    `json:"answer"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// CaptureStore persists opt-in captures. SQLCaptureStore is the real one.
type CaptureStore interface {
	Save(ctx context.Context, c Capture, retentionDays int) error
	List(ctx context.Context, keyID int, limit int) ([]Capture, error)
	PurgeExpired(ctx context.Context) (int64, error)
}

// SQLCaptureStore reads and writes captured_prompts through the same tiny
// interfaces the other stores use.
type SQLCaptureStore struct {
	Exec  Execer
	Query Queryer
}

func (s SQLCaptureStore) Save(ctx context.Context, c Capture, retentionDays int) error {
	if retentionDays <= 0 {
		retentionDays = 30
	}
	payload, nonce, err := EncryptJSON(capturePayload{Prompt: c.Prompt, Answer: c.Answer})
	if err != nil {
		return err
	}
	expires := time.Now().Add(time.Duration(retentionDays) * 24 * time.Hour)
	_, err = s.Exec.Exec(ctx,
		`INSERT INTO captured_prompts (key_id, trace_id, model, payload, nonce, expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		c.KeyID, c.TraceID, c.Model, payload, nonce, expires)
	return err
}

func (s SQLCaptureStore) List(ctx context.Context, keyID int, limit int) ([]Capture, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	var (
		rows Rows
		err  error
	)
	if keyID > 0 {
		rows, err = s.Query.Query(ctx,
			`SELECT id, key_id, trace_id, model, payload, nonce, created_at, expires_at
			 FROM captured_prompts
			 WHERE key_id = $1 AND expires_at > now()
			 ORDER BY created_at DESC LIMIT $2`, keyID, limit)
	} else {
		rows, err = s.Query.Query(ctx,
			`SELECT id, key_id, trace_id, model, payload, nonce, created_at, expires_at
			 FROM captured_prompts
			 WHERE expires_at > now()
			 ORDER BY created_at DESC LIMIT $1`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Capture
	for rows.Next() {
		var (
			c       Capture
			payload []byte
			nonce   []byte
		)
		if err := rows.Scan(&c.ID, &c.KeyID, &c.TraceID, &c.Model, &payload, &nonce, &c.CreatedAt, &c.ExpiresAt); err != nil {
			return nil, err
		}
		var p capturePayload
		if err := DecryptJSON(payload, nonce, &p); err != nil {
			return nil, err
		}
		c.Prompt, c.Answer = p.Prompt, p.Answer
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s SQLCaptureStore) PurgeExpired(ctx context.Context) (int64, error) {
	return s.Exec.Exec(ctx, `DELETE FROM captured_prompts WHERE expires_at < now()`)
}

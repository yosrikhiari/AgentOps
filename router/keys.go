package router

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"
)

// APIKey is one virtual key. Only the SHA-256 of the secret is ever stored; the secret
// itself is printed once at creation and never again.
type APIKey struct {
	ID           int
	Name         string
	RPM          int   // requests per minute, 0 = unlimited
	BudgetTokens int64 // lifetime token budget, 0 = unlimited
	TokensUsed   int64
	SpendUSD     float64 // cumulative spend in USD
	Disabled     bool
	AllowedTools []string   // empty = all tools allowed
	DataPolicy   DataPolicy // local_only or cloud_ok

	// Opt-in capture: when enabled, the prompt and answer are encrypted at
	// rest and kept for CaptureRetentionDays (default 30). Off by default.
	CaptureEnabled       bool
	CaptureRetentionDays int

	// Monthly spend budget in USD (0 = unlimited). SpendMonthUSD counts the
	// current calendar month; AddSpend rolls it over when the month changes.
	MonthlyBudgetUSD float64
	SpendMonthUSD    float64
	SpendMonth       string
}

// ModelPrice is the per-1k-token price for a model.
type ModelPrice struct {
	Model         string
	PricePer1kIn  float64
	PricePer1kOut float64
	Currency      string
}

// DefaultPrices returns built-in price estimates (Ollama = $0, cloud = provider rate).
func DefaultPrices() map[string]ModelPrice {
	return map[string]ModelPrice{
		"qwen2.5:3b-instruct":        {Model: "qwen2.5:3b-instruct", PricePer1kIn: 0, PricePer1kOut: 0, Currency: "USD"},
		"qwen2.5:7b-instruct-q4_K_M": {Model: "qwen2.5:7b-instruct-q4_K_M", PricePer1kIn: 0, PricePer1kOut: 0, Currency: "USD"},
		"openai/gpt-oss-20b":         {Model: "openai/gpt-oss-20b", PricePer1kIn: 0.0001, PricePer1kOut: 0.0002, Currency: "USD"},
		"llama-3.1-8b-instant":       {Model: "llama-3.1-8b-instant", PricePer1kIn: 0.00005, PricePer1kOut: 0.00008, Currency: "USD"},
	}
}

// PriceFor returns the price for a model, falling back to free (Ollama default).
func PriceFor(model string, prices map[string]ModelPrice) ModelPrice {
	if p, ok := prices[model]; ok {
		return p
	}
	// Default: free (local model)
	return ModelPrice{Model: model, PricePer1kIn: 0, PricePer1kOut: 0, Currency: "USD"}
}

// SpendFor computes the USD cost of a request.
func SpendFor(model string, promptTokens, completionTokens int, prices map[string]ModelPrice) float64 {
	p := PriceFor(model, prices)
	return (float64(promptTokens)/1000.0)*p.PricePer1kIn + (float64(completionTokens)/1000.0)*p.PricePer1kOut
}

var (
	ErrKeyNotFound = errors.New("api key not found")
	ErrKeyDisabled = errors.New("api key disabled")
)

// KeyStore is what the gateway needs from persistence. SQLKeyStore is the real one,
// MemKeyStore serves tests.
type KeyStore interface {
	// Lookup returns the key for a secret's hash.
	Lookup(ctx context.Context, keyHash string) (APIKey, error)
	// AddUsage adds tokens to the key's lifetime counter.
	AddUsage(ctx context.Context, id int, tokens int64) error
	// AddSpend adds USD spend to the key's lifetime counter.
	AddSpend(ctx context.Context, id int, usd float64) error
	// AllowedTools returns the list of tools this key may call (empty = all).
	AllowedTools(ctx context.Context, keyID int) ([]string, error)
	// SetCapture toggles opt-in capture and its retention window for a key.
	SetCapture(ctx context.Context, id int, enabled bool, retentionDays int) error
	// SetMonthlyBudget sets the monthly USD cap (0 = unlimited).
	SetMonthlyBudget(ctx context.Context, id int, usd float64) error
	// List returns all keys with their spend (for the console).
	List(ctx context.Context) ([]APIKey, error)
}

// NewSecret returns a fresh secret ("ak_" + 32 hex chars) and its hash.
func NewSecret() (secret, hash string) {
	var b [16]byte
	_, _ = rand.Read(b[:])
	secret = "ak_" + hex.EncodeToString(b[:])
	return secret, HashSecret(secret)
}

func HashSecret(secret string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(secret)))
	return hex.EncodeToString(sum[:])
}

// MemKeyStore is an in-memory KeyStore for tests and for the --create-key dry path.
type MemKeyStore struct {
	mu   sync.Mutex
	keys map[string]*APIKey // by hash
	next int
}

func NewMemKeyStore() *MemKeyStore { return &MemKeyStore{keys: map[string]*APIKey{}} }

// Create registers a key and returns its secret.
func (m *MemKeyStore) Create(name string, rpm int, budget int64) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	secret, hash := NewSecret()
	m.next++
	m.keys[hash] = &APIKey{ID: m.next, Name: name, RPM: rpm, BudgetTokens: budget, CaptureRetentionDays: 30}
	return secret
}

func (m *MemKeyStore) Disable(secret string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if k, ok := m.keys[HashSecret(secret)]; ok {
		k.Disabled = true
	}
}

func (m *MemKeyStore) Lookup(ctx context.Context, keyHash string) (APIKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k, ok := m.keys[keyHash]
	if !ok {
		return APIKey{}, ErrKeyNotFound
	}
	return *k, nil
}

func (m *MemKeyStore) AddUsage(ctx context.Context, id int, tokens int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range m.keys {
		if k.ID == id {
			k.TokensUsed += tokens
			return nil
		}
	}
	return ErrKeyNotFound
}

func (m *MemKeyStore) AddSpend(ctx context.Context, id int, usd float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	month := time.Now().Format("2006-01")
	for _, k := range m.keys {
		if k.ID == id {
			if k.SpendMonth != month {
				k.SpendMonth = month
				k.SpendMonthUSD = 0
			}
			k.SpendUSD += usd
			k.SpendMonthUSD += usd
			return nil
		}
	}
	return ErrKeyNotFound
}

func (m *MemKeyStore) SetCapture(ctx context.Context, id int, enabled bool, retentionDays int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range m.keys {
		if k.ID == id {
			k.CaptureEnabled = enabled
			if retentionDays > 0 {
				k.CaptureRetentionDays = retentionDays
			}
			return nil
		}
	}
	return ErrKeyNotFound
}

func (m *MemKeyStore) SetMonthlyBudget(ctx context.Context, id int, usd float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range m.keys {
		if k.ID == id {
			k.MonthlyBudgetUSD = usd
			return nil
		}
	}
	return ErrKeyNotFound
}

func (m *MemKeyStore) AllowedTools(ctx context.Context, keyID int) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range m.keys {
		if k.ID == keyID {
			return k.AllowedTools, nil
		}
	}
	return nil, ErrKeyNotFound
}

func (m *MemKeyStore) List(ctx context.Context) ([]APIKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []APIKey
	for _, k := range m.keys {
		out = append(out, *k)
	}
	return out, nil
}

// SQLKeyStore reads api_keys through the same tiny interfaces the other packages use.
type SQLKeyStore struct {
	Exec  Execer
	Query Queryer
}

type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (int64, error)
}

type Rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close()
}

type Queryer interface {
	Query(ctx context.Context, sql string, args ...any) (Rows, error)
}

func (s SQLKeyStore) Lookup(ctx context.Context, keyHash string) (APIKey, error) {
	rows, err := s.Query.Query(ctx,
		`SELECT id, name, rpm, budget_tokens, tokens_used, disabled, spend_usd, data_policy,
		        capture_enabled, capture_retention_days, monthly_budget_usd, spend_month_usd, spend_month
		 FROM api_keys WHERE key_hash = $1`, keyHash)
	if err != nil {
		return APIKey{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		return APIKey{}, ErrKeyNotFound
	}
	var k APIKey
	if err := rows.Scan(&k.ID, &k.Name, &k.RPM, &k.BudgetTokens, &k.TokensUsed, &k.Disabled, &k.SpendUSD, &k.DataPolicy,
		&k.CaptureEnabled, &k.CaptureRetentionDays, &k.MonthlyBudgetUSD, &k.SpendMonthUSD, &k.SpendMonth); err != nil {
		return APIKey{}, err
	}
	return k, rows.Err()
}

func (s SQLKeyStore) AddUsage(ctx context.Context, id int, tokens int64) error {
	_, err := s.Exec.Exec(ctx, `UPDATE api_keys SET tokens_used = tokens_used + $2 WHERE id = $1`, id, tokens)
	return err
}

func (s SQLKeyStore) AddSpend(ctx context.Context, id int, usd float64) error {
	_, err := s.Exec.Exec(ctx, `UPDATE api_keys
		SET spend_usd = spend_usd + $2,
		    spend_month_usd = CASE WHEN spend_month = to_char(now(), 'YYYY-MM') THEN spend_month_usd + $2 ELSE $2 END,
		    spend_month = to_char(now(), 'YYYY-MM')
		WHERE id = $1`, id, usd)
	return err
}

func (s SQLKeyStore) SetCapture(ctx context.Context, id int, enabled bool, retentionDays int) error {
	if retentionDays <= 0 {
		retentionDays = 30
	}
	_, err := s.Exec.Exec(ctx,
		`UPDATE api_keys SET capture_enabled = $2, capture_retention_days = $3 WHERE id = $1`,
		id, enabled, retentionDays)
	return err
}

func (s SQLKeyStore) SetMonthlyBudget(ctx context.Context, id int, usd float64) error {
	_, err := s.Exec.Exec(ctx, `UPDATE api_keys SET monthly_budget_usd = $2 WHERE id = $1`, id, usd)
	return err
}

func (s SQLKeyStore) AllowedTools(ctx context.Context, keyID int) ([]string, error) {
	rows, err := s.Query.Query(ctx, `SELECT tool FROM api_key_tools WHERE key_id = $1`, keyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tools []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		tools = append(tools, t)
	}
	return tools, rows.Err()
}

func (s SQLKeyStore) List(ctx context.Context) ([]APIKey, error) {
	rows, err := s.Query.Query(ctx, `SELECT id, name, rpm, budget_tokens, tokens_used, disabled, spend_usd, data_policy,
		capture_enabled, capture_retention_days, monthly_budget_usd, spend_month_usd, spend_month FROM api_keys`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIKey
	for rows.Next() {
		var k APIKey
		if err := rows.Scan(&k.ID, &k.Name, &k.RPM, &k.BudgetTokens, &k.TokensUsed, &k.Disabled, &k.SpendUSD, &k.DataPolicy,
			&k.CaptureEnabled, &k.CaptureRetentionDays, &k.MonthlyBudgetUSD, &k.SpendMonthUSD, &k.SpendMonth); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// Create inserts a new key and returns the secret (printed once by --create-key).
func (s SQLKeyStore) Create(ctx context.Context, name string, rpm int, budget int64) (string, error) {
	secret, hash := NewSecret()
	_, err := s.Exec.Exec(ctx,
		`INSERT INTO api_keys (name, key_hash, rpm, budget_tokens) VALUES ($1, $2, $3, $4)`, name, hash, rpm, budget)
	if err != nil {
		return "", err
	}
	return secret, nil
}

// RateLimiter is a per-key fixed window of one minute — simple, in-memory, good enough
// for one gateway process. Allow reports whether the request may proceed and, if not,
// how long until the window resets.
type RateLimiter struct {
	mu      sync.Mutex
	windows map[int]*window
	now     func() time.Time
}

type window struct {
	start time.Time
	count int
}

func NewRateLimiter() *RateLimiter {
	return &RateLimiter{windows: map[int]*window{}, now: time.Now}
}

func (r *RateLimiter) Allow(keyID, rpm int) (bool, time.Duration) {
	if rpm <= 0 {
		return true, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	w, ok := r.windows[keyID]
	if !ok || now.Sub(w.start) >= time.Minute {
		w = &window{start: now}
		r.windows[keyID] = w
	}
	if w.count >= rpm {
		return false, time.Minute - now.Sub(w.start)
	}
	w.count++
	return true, 0
}

package router

import (
	"context"
	"fmt"
	"log"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"time"

	"tower/evals"
)

// ShadowResult is one sampled quality-tier completion graded against the fast
// model. No prompt or answer text is stored (same rule as spans).
type ShadowResult struct {
	ID            int64     `json:"id"`
	CreatedAt     time.Time `json:"created_at"`
	TraceID       string    `json:"trace_id"`
	TaskType      string    `json:"task_type"`
	QualityModel  string    `json:"quality_model"`
	FastModel     string    `json:"fast_model"`
	QualityScore  int       `json:"quality_score"`
	FastScore     int       `json:"fast_score"`
	QualityMS     int       `json:"quality_ms"`
	FastMS        int       `json:"fast_ms"`
	QualityTokens int       `json:"quality_tokens"`
	FastTokens    int       `json:"fast_tokens"`
}

// ShadowStore persists shadow results. Nil means shadowing is disabled.
type ShadowStore interface {
	SaveShadow(ctx context.Context, r ShadowResult) error
	ListShadow(ctx context.Context, limit int) ([]ShadowResult, error)
	ShadowByTaskType(ctx context.Context) ([]ShadowTaskStat, error)
}

// SQLShadowStore persists shadow results in Postgres.
type SQLShadowStore struct {
	Exec  Execer
	Query Queryer
}

func (s SQLShadowStore) SaveShadow(ctx context.Context, r ShadowResult) error {
	_, err := s.Exec.Exec(ctx, `INSERT INTO shadow_results
		(created_at, trace_id, task_type, quality_model, fast_model, quality_score, fast_score, quality_ms, fast_ms, quality_tokens, fast_tokens)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		r.CreatedAt, r.TraceID, r.TaskType, r.QualityModel, r.FastModel,
		r.QualityScore, r.FastScore, r.QualityMS, r.FastMS, r.QualityTokens, r.FastTokens)
	return err
}

func (s SQLShadowStore) ListShadow(ctx context.Context, limit int) ([]ShadowResult, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.Query.Query(ctx, `SELECT id, created_at, trace_id, task_type, quality_model, fast_model,
		quality_score, fast_score, quality_ms, fast_ms, quality_tokens, fast_tokens
		FROM shadow_results ORDER BY created_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShadowResult
	for rows.Next() {
		var r ShadowResult
		if err := rows.Scan(&r.ID, &r.CreatedAt, &r.TraceID, &r.TaskType, &r.QualityModel, &r.FastModel,
			&r.QualityScore, &r.FastScore, &r.QualityMS, &r.FastMS, &r.QualityTokens, &r.FastTokens); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ShadowTaskStat is the per-task-type promotion evidence. The decision is
// computed from the same data the console shows: no hidden state.
type ShadowTaskStat struct {
	TaskType     string  `json:"task_type"`
	N            int     `json:"n"`
	FastMean     float64 `json:"fast_mean"`
	QualityMean  float64 `json:"quality_mean"`
	Delta        float64 `json:"delta"` // fast - quality
	PValue       float64 `json:"p_value"`
	FastP50MS    int     `json:"fast_p50_ms"`
	QualityP50MS int     `json:"quality_p50_ms"`
	Promote      bool    `json:"promote"`
	Reason       string  `json:"reason"`
}

type shadowPair struct {
	q, f     float64
	qms, fms int
}

func (s SQLShadowStore) ShadowByTaskType(ctx context.Context) ([]ShadowTaskStat, error) {
	rows, err := s.Query.Query(ctx, `SELECT task_type, quality_score, fast_score, quality_ms, fast_ms
		FROM shadow_results WHERE quality_score > 0 AND fast_score > 0 ORDER BY task_type, created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := map[string][]shadowPair{}
	for rows.Next() {
		var task string
		var qs, fs, qms, fms int
		if err := rows.Scan(&task, &qs, &fs, &qms, &fms); err != nil {
			return nil, err
		}
		if task == "" {
			task = "unknown"
		}
		groups[task] = append(groups[task], shadowPair{q: float64(qs), f: float64(fs), qms: qms, fms: fms})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]ShadowTaskStat, 0, len(groups))
	for task, pairs := range groups {
		out = append(out, shadowStat(task, pairs))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Promote != out[j].Promote {
			return out[i].Promote
		}
		return out[i].TaskType < out[j].TaskType
	})
	return out, nil
}

func shadowStat(task string, pairs []shadowPair) ShadowTaskStat {
	var qsum, fsum float64
	qScores := make([]float64, 0, len(pairs))
	fScores := make([]float64, 0, len(pairs))
	qms := make([]int, 0, len(pairs))
	fms := make([]int, 0, len(pairs))
	for _, p := range pairs {
		qsum += p.q
		fsum += p.f
		qScores = append(qScores, p.q)
		fScores = append(fScores, p.f)
		qms = append(qms, p.qms)
		fms = append(fms, p.fms)
	}
	n := len(pairs)
	qMean := qsum / float64(n)
	fMean := fsum / float64(n)
	delta := fMean - qMean
	p := evals.WelchPValue(fScores, qScores)
	st := ShadowTaskStat{
		TaskType: task, N: n, FastMean: fMean, QualityMean: qMean, Delta: delta, PValue: p,
		FastP50MS: percentileInt(fms, 50), QualityP50MS: percentileInt(qms, 50),
	}
	st.Promote, st.Reason = shadowPromotionDecision(n, fMean, qMean, p)
	return st
}

func shadowPromotionDecision(n int, fastMean, qualityMean, p float64) (bool, string) {
	const minN = 100
	const alpha = 0.05
	// Small quality margin tolerance: fast can be slightly lower and still be "not worse"
	// for promotion only when statistically indistinguishable? No - be conservative:
	// promote when fast >= quality - 0.1 and significantly not worse / better.
	// Simpler and defensible: n>=100, p<0.05, fastMean >= qualityMean.
	if n < minN {
		return false, fmt.Sprintf("tied — need %d more samples (n=%d, gate %d)", minN-n, n, minN)
	}
	if fastMean < qualityMean {
		return false, fmt.Sprintf("quality leads by %.2f (p=%.3f, n=%d)", qualityMean-fastMean, p, n)
	}
	if p >= alpha {
		return false, fmt.Sprintf("tied — not significant (p=%.3f, n=%d)", p, n)
	}
	return true, fmt.Sprintf("promote fast (Δ=+%.2f, p=%.3f, n=%d)", fastMean-qualityMean, p, n)
}

func percentileInt(vals []int, pct int) int {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]int(nil), vals...)
	sort.Ints(cp)
	idx := (pct * (len(cp) - 1)) / 100
	return cp[idx]
}

// MemShadowStore is a test/dev in-memory shadow store.
type MemShadowStore struct {
	mu   sync.Mutex
	rows []ShadowResult
	next int64
}

func (m *MemShadowStore) SaveShadow(_ context.Context, r ShadowResult) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.next++
	r.ID = m.next
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	m.rows = append(m.rows, r)
	return nil
}

func (m *MemShadowStore) ListShadow(_ context.Context, limit int) ([]ShadowResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	out := make([]ShadowResult, 0, min(limit, len(m.rows)))
	for i := len(m.rows) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, m.rows[i])
	}
	return out, nil
}

func (m *MemShadowStore) ShadowByTaskType(_ context.Context) ([]ShadowTaskStat, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	groups := map[string][]shadowPair{}
	for _, r := range m.rows {
		if r.QualityScore <= 0 || r.FastScore <= 0 {
			continue
		}
		task := r.TaskType
		if task == "" {
			task = "unknown"
		}
		groups[task] = append(groups[task], shadowPair{q: float64(r.QualityScore), f: float64(r.FastScore), qms: r.QualityMS, fms: r.FastMS})
	}
	out := make([]ShadowTaskStat, 0, len(groups))
	for task, pairs := range groups {
		out = append(out, shadowStat(task, pairs))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Promote != out[j].Promote {
			return out[i].Promote
		}
		return out[i].TaskType < out[j].TaskType
	})
	return out, nil
}

// ShadowPromotionSummary is the aggregate response for the console.
type ShadowPromotionSummary struct {
	Enabled     bool             `json:"enabled"`
	Autopromote bool             `json:"autopromote"`
	SampleRate  float64          `json:"sample_rate"`
	Total       int              `json:"total"`
	ByTaskType  []ShadowTaskStat `json:"by_task_type"`
	Recent      []ShadowResult   `json:"recent"`
}

// maybeShadow samples quality-tier completions, runs the fast model in the
// background, grades both answers with the same rubric, and stores the evidence.
// No prompt or answer text is persisted.
func (s *Server) maybeShadow(req ChatRequest, out ChatResponse, traceID string, qualityMS int) {
	if s.ShadowStore == nil || s.ShadowCompleter == nil || s.ShadowRate <= 0 {
		return
	}
	if out.Tier != "quality" || out.AnsweredBy == "router" {
		return
	}
	if req.Sensitive || IsSensitive(req.Messages, s.SensitiveKeywords) {
		return
	}
	if rand.Float64() > s.ShadowRate {
		return
	}
	fastRef := s.fastModelRef()
	if fastRef.Model == "" || fastRef.Model == out.Model {
		return
	}
	s.shadowOnce.Do(func() { s.shadowSem = make(chan struct{}, 2) })

	msgs := req.Messages
	if len(msgs) == 0 {
		msgs = []Message{{Role: "user", Content: req.Prompt}}
	}
	prompt := lastUserContent(msgs)
	if strings.TrimSpace(prompt) == "" || strings.TrimSpace(out.Text) == "" {
		return
	}
	sig := Analyse(prompt)

	select {
	case s.shadowSem <- struct{}{}:
	default:
		return // busy; drop sample rather than queue unbounded work
	}
	go func() {
		defer func() { <-s.shadowSem }()
		ctx, cancel := context.WithTimeout(context.Background(), s.RequestTimeout)
		defer cancel()
		t0 := time.Now()
		fastText, fastUsage, err := fastRef.Backend.Generate(ctx, fastRef.Model, msgs, req.MaxTokens)
		fastMS := int(time.Since(t0).Milliseconds())
		if err != nil || strings.TrimSpace(fastText) == "" {
			return
		}
		// Grade both answers with the same rubric. Grading errors drop the sample
		// rather than storing a misleading zero.
		qScore, err := evals.GradeAnswerV2(ctx, s.ShadowCompleter, prompt, out.Text)
		if err != nil || qScore.Value == 0 {
			log.Printf("shadow: quality grade failed: %v", err)
			return
		}
		fScore, err := evals.GradeAnswerV2(ctx, s.ShadowCompleter, prompt, fastText)
		if err != nil || fScore.Value == 0 {
			log.Printf("shadow: fast grade failed: %v", err)
			return
		}
		rec := ShadowResult{
			CreatedAt:     time.Now().UTC(),
			TraceID:       traceID,
			TaskType:      string(sig.Intent),
			QualityModel:  out.Model,
			FastModel:     fastRef.Model,
			QualityScore:  qScore.Value,
			FastScore:     fScore.Value,
			QualityMS:     qualityMS,
			FastMS:        fastMS,
			QualityTokens: out.Usage.TotalTokens,
			FastTokens:    fastUsage.TotalTokens,
		}
		if err := s.ShadowStore.SaveShadow(context.Background(), rec); err != nil {
			log.Printf("shadow: save: %v", err)
		}
	}()
}

func (s *Server) fastModelRef() ModelRef {
	for _, m := range s.Models {
		if m.Tier == "fast" {
			return m
		}
	}
	if len(s.Models) > 0 {
		return s.Models[0]
	}
	return ModelRef{}
}

// shadowPromoted reports whether the task type has enough evidence to route to
// fast instead of quality. Decisions are cached for 60s to avoid a DB query per
// request. Only used when ShadowAutopromote is enabled.
func (s *Server) shadowPromoted(taskType string) bool {
	if !s.ShadowAutopromote || s.ShadowStore == nil || taskType == "" {
		return false
	}
	s.shadowPromoMu.RLock()
	fresh := time.Since(s.shadowPromoAt) < 60*time.Second
	promote := s.shadowPromo[taskType]
	s.shadowPromoMu.RUnlock()
	if fresh {
		return promote
	}
	s.shadowPromoMu.Lock()
	defer s.shadowPromoMu.Unlock()
	if time.Since(s.shadowPromoAt) < 60*time.Second {
		return s.shadowPromo[taskType]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	stats, err := s.ShadowStore.ShadowByTaskType(ctx)
	if err != nil {
		// Keep stale cache on error; don't flip routing on a transient DB blip.
		s.shadowPromoAt = time.Now()
		if s.shadowPromo == nil {
			s.shadowPromo = map[string]bool{}
		}
		return s.shadowPromo[taskType]
	}
	m := make(map[string]bool, len(stats))
	for _, st := range stats {
		if st.Promote {
			m[st.TaskType] = true
		}
	}
	s.shadowPromo = m
	s.shadowPromoAt = time.Now()
	return m[taskType]
}

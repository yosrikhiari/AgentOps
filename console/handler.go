package console

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"tower/audit"
	"tower/gpu"
	"tower/router"
)

//go:embed static
var staticFS embed.FS

// Deps is everything the console needs from the rest of the binary. Every field but
// Store and Router is optional; missing actions answer 501.
type Deps struct {
	Store         Store
	Router        *router.Server
	Drift         func(ctx context.Context, golden string) (any, error)
	RunEval       func(ctx context.Context, golden string) error
	StartWorkflow func(ctx context.Context, input, verifier string) (string, error)
	ResumeWork    func(ctx context.Context, id string) error
	GoldenVersion string
	Version       string
	// GPU is Track U's live snapshot; nil when the prober is off (tests,
	// non-GPU builds) and the page renders the empty state.
	GPU func() gpu.Snapshot
}

// Handler serves the UI at / and the console JSON under /v1/. It nests router endpoints
// nowhere — main.go mounts both on one mux.
type Handler struct {
	deps Deps
	mux  *http.ServeMux

	mu         sync.Mutex
	evalBusy   bool
	evalLast   evalStatus
	evalCancel context.CancelFunc
}

type evalStatus struct {
	Running    bool      `json:"running"`
	StartedAt  time.Time `json:"started_at,omitempty"`
	FinishedAt time.Time `json:"finished_at,omitempty"`
	Error      string    `json:"error,omitempty"`
	Golden     string    `json:"golden_version,omitempty"`
	Progress   string    `json:"progress,omitempty"`
	ETA        string    `json:"eta,omitempty"`
}

func New(deps Deps) *Handler {
	h := &Handler{deps: deps, mux: http.NewServeMux()}
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(err)
	}
	h.mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(sub))))
	// Browsers ask for a favicon on every page load. Answering 204 stops the console
	// logging a 404 on a page that is working - which is exactly how a healthy page
	// looked buggy during the first end-to-end pass.
	h.mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	h.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, sub, "index.html")
	})
	h.mux.HandleFunc("GET /v1/overview", h.overview)
	h.mux.HandleFunc("GET /v1/metrics/series", h.metricSeries)
	h.mux.HandleFunc("GET /v1/requests", h.requests)
	h.mux.HandleFunc("GET /v1/evals/runs", h.evalRuns)
	h.mux.HandleFunc("GET /v1/benchmarks", h.benchmarks)
	h.mux.HandleFunc("GET /v1/activity", h.activity)
	h.mux.HandleFunc("GET /v1/evals/status", h.evalStatus)
	h.mux.HandleFunc("GET /v1/spend", h.spend)
	h.mux.HandleFunc("POST /v1/spend/budget", h.spendBudget)
	h.mux.HandleFunc("GET /v1/captures", h.captures)
	h.mux.HandleFunc("POST /v1/captures/config", h.captureConfig)
	h.mux.HandleFunc("GET /v1/shadow", h.shadow)
	h.mux.HandleFunc("POST /v1/evals/run", h.evalRun)
	h.mux.HandleFunc("POST /v1/evals/cancel", h.evalCancelRun)
	h.mux.HandleFunc("GET /v1/workflows", h.workflows)
	h.mux.HandleFunc("POST /v1/workflows", h.startWorkflow)
	h.mux.HandleFunc("POST /v1/workflows/{id}/resume", h.resumeWorkflow)
	h.mux.HandleFunc("GET /v1/gpu", h.gpu)
	h.mux.HandleFunc("GET /v1/conversations", h.conversations)
	h.mux.HandleFunc("POST /v1/conversations", h.createConversation)
	h.mux.HandleFunc("GET /v1/conversations/{id}/messages", h.convMessages)
	h.mux.HandleFunc("POST /v1/conversations/{id}/messages", h.appendMessage)
	h.mux.HandleFunc("DELETE /v1/conversations/{id}", h.deleteConversation)
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

// Routes lists the paths this handler owns, so main.go can mount them individually
// next to the router's own /v1 endpoints.
func (h *Handler) Routes() []string {
	return []string{"GET /{$}", "GET /favicon.ico", "GET /static/", "GET /v1/overview", "GET /v1/metrics/series", "GET /v1/requests", "GET /v1/evals/runs", "GET /v1/benchmarks", "GET /v1/activity",
		"GET /v1/evals/status", "POST /v1/evals/run", "POST /v1/evals/cancel", "GET /v1/spend", "POST /v1/spend/budget",
		"GET /v1/captures", "POST /v1/captures/config", "GET /v1/shadow", "GET /v1/workflows", "POST /v1/workflows", "POST /v1/workflows/{id}/resume",
		"GET /v1/gpu",
		"GET /v1/conversations", "POST /v1/conversations", "GET /v1/conversations/{id}/messages",
		"POST /v1/conversations/{id}/messages", "DELETE /v1/conversations/{id}"}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		// Marshal first: a value encoding/json rejects (NaN from a 0/0 metric)
		// must be a loud 502, never headers with an empty body that the
		// console would render as nothing with no Retry.
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": map[string]any{"code": "store_unavailable", "message": "unencodable response"}})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": msg}})
}

func limitParam(r *http.Request, def, max int) int {
	n, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

func (h *Handler) overview(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	ov, err := h.deps.Store.Overview(ctx)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "store_unavailable", "span store unavailable")
		return
	}
	out := map[string]any{"version": h.deps.Version, "golden_version": h.deps.GoldenVersion, "traffic": ov,
		"judge_cost_usd": 0.0}
	if h.deps.Router != nil {
		models := make([]map[string]any, 0, len(h.deps.Router.Models))
		for _, ref := range h.deps.Router.Models {
			m := map[string]any{"model": ref.Model, "tier": ref.Tier, "backend": ref.Backend.Name()}
			if h.deps.Router.Prober != nil {
				m["up"] = h.deps.Router.Prober.Up(ref.Backend.Name())
			}
			models = append(models, m)
		}
		out["models"] = models
		if h.deps.Router.Prober != nil {
			out["backends"] = h.deps.Router.Prober.Statuses()
		}
		snap := h.deps.Router.Metrics.Snapshot()
		totals := map[string]any{}
		for name, s := range snap {
			totals[name] = map[string]uint64{"requests": s.Requests, "errors": s.Errors, "tokens": s.Tokens}
		}
		out["since_start"] = totals
	}
	if h.deps.Drift != nil {
		if rep, err := h.deps.Drift(ctx, h.deps.GoldenVersion); err == nil {
			out["drift"] = rep
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// metricSeries is the Metrics page's only data source: a bounded window of
// buckets aggregated from spans. Windows are a closed set and the step is
// derived server-side, so a client cannot ask for a million points.
func (h *Handler) metricSeries(w http.ResponseWriter, r *http.Request) {
	window := r.URL.Query().Get("window")
	label := "1h"
	var span time.Duration
	switch window {
	case "", "1h":
		span = time.Hour
	case "6h":
		span = 6 * time.Hour
		label = "6h"
	case "24h":
		span = 24 * time.Hour
		label = "24h"
	default:
		writeErr(w, http.StatusBadRequest, "bad_request", "window must be 1h, 6h or 24h")
		return
	}
	step := time.Minute
	switch {
	case span >= 24*time.Hour:
		step = 15 * time.Minute
	case span >= 6*time.Hour:
		step = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	now := time.Now()
	points, err := h.deps.Store.MetricSeries(ctx, now.Add(-span), now, step)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "store_unavailable", "span store unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"window": label, "step_s": int(step.Seconds()), "points": points,
	})
}

func (h *Handler) requests(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	reqs, err := h.deps.Store.RecentRequests(ctx, limitParam(r, 30, 200))
	if err != nil {
		writeErr(w, http.StatusBadGateway, "store_unavailable", "span store unavailable")
		return
	}
	if reqs == nil {
		reqs = []Request{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"requests": reqs})
}

func (h *Handler) evalRuns(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	golden := r.URL.Query().Get("golden")
	if golden == "" {
		golden = h.deps.GoldenVersion
	}
	runs, err := h.deps.Store.EvalRuns(ctx, golden, limitParam(r, 50, 500))
	if err != nil {
		writeErr(w, http.StatusBadGateway, "store_unavailable", "eval store unavailable")
		return
	}
	if runs == nil {
		runs = []EvalRun{}
	}
	out := map[string]any{"golden_version": golden, "runs": runs}
	if h.deps.Drift != nil {
		if rep, err := h.deps.Drift(ctx, golden); err == nil {
			out["drift"] = rep
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// benchmarks serves Track L's model comparison: the latest scored run per
// model over one golden version, per-scenario splits, and the verdict (tied
// below the n≥100 significance gate, by design).
func (h *Handler) benchmarks(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	golden := r.URL.Query().Get("golden")
	if golden == "" {
		golden = h.deps.GoldenVersion
	}
	in, err := h.deps.Store.BenchmarkData(ctx, golden)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "store_unavailable", "eval store unavailable")
		return
	}
	c := BuildComparison(in)
	writeJSON(w, http.StatusOK, map[string]any{"golden_version": golden, "comparison": c, "history": in.History})
}

// activity serves the Track S transition trail (read-only; writers live in
// main.go call sites). No Tower page yet by design — JSON first, page later.
func (h *Handler) activity(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	entries, err := h.deps.Store.Activity(ctx,
		r.URL.Query().Get("entity"), r.URL.Query().Get("id"), limitParam(r, 100, 1000))
	if err != nil {
		writeErr(w, http.StatusBadGateway, "store_unavailable", "audit store unavailable")
		return
	}
	if entries == nil {
		entries = []audit.LoggedEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

// gpu serves what the prober last measured plus the stored history. It is a
// read of in-memory state plus one indexed query: it never calls nvidia-smi, so
// a scrape cannot cost 100 ms.
func (h *Handler) gpu(w http.ResponseWriter, r *http.Request) {
	now := gpu.Snapshot{At: time.Now().UTC(), Error: "GPU prober not running"}
	if h.deps.GPU != nil {
		now = h.deps.GPU()
	}
	since := time.Now().Add(-6 * time.Hour)
	if v := r.URL.Query().Get("since"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= time.Minute && d <= 168*time.Hour {
			since = time.Now().Add(-d)
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	hist, err := h.deps.Store.GPUSamples(ctx, since, 720)
	if hist == nil {
		hist = []gpu.Sample{} // gpu.Series returns nil for no rows; null breaks the page
	}
	out := map[string]any{"now": now, "history": hist}
	if err != nil {
		// The live reading is measured locally, not read from Postgres, so a
		// dead database must not take the GPU page down with it: that is
		// exactly when an operator wants to see the card. Keep the 200, hand
		// back "now", and say why the chart has no history instead of making
		// "no samples yet" and "store unreachable" look the same.
		out["history_error"] = "gpu store unavailable"
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) spend(w http.ResponseWriter, r *http.Request) {
	if h.deps.Router == nil || h.deps.Router.Keys == nil {
		writeErr(w, http.StatusNotImplemented, "not_configured", "key store not configured")
		return
	}
	keys, err := h.deps.Router.Keys.List(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, "store_unavailable", "key store unavailable")
		return
	}
	type keySpend struct {
		ID                   int     `json:"id"`
		Name                 string  `json:"name"`
		Tokens               int64   `json:"tokens_used"`
		SpendUSD             float64 `json:"spend_usd"`
		MonthlyBudgetUSD     float64 `json:"monthly_budget_usd"`
		SpendMonthUSD        float64 `json:"spend_month_usd"`
		CaptureEnabled       bool    `json:"capture_enabled"`
		CaptureRetentionDays int     `json:"capture_retention_days"`
	}
	out := make([]keySpend, 0, len(keys))
	for _, k := range keys {
		out = append(out, keySpend{
			ID: k.ID, Name: k.Name, Tokens: k.TokensUsed, SpendUSD: k.SpendUSD,
			MonthlyBudgetUSD: k.MonthlyBudgetUSD, SpendMonthUSD: k.SpendMonthUSD,
			CaptureEnabled: k.CaptureEnabled, CaptureRetentionDays: k.CaptureRetentionDays,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": out})
}

// spendBudget sets a key's monthly USD cap (0 = unlimited).
func (h *Handler) spendBudget(w http.ResponseWriter, r *http.Request) {
	if h.deps.Router == nil || h.deps.Router.Keys == nil {
		writeErr(w, http.StatusNotImplemented, "not_configured", "key store not configured")
		return
	}
	var body struct {
		KeyID     int     `json:"key_id"`
		BudgetUSD float64 `json:"monthly_budget_usd"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}
	if body.KeyID <= 0 {
		writeErr(w, http.StatusBadRequest, "bad_request", "key_id is required")
		return
	}
	if body.BudgetUSD < 0 {
		writeErr(w, http.StatusBadRequest, "bad_request", "monthly_budget_usd must be >= 0")
		return
	}
	if err := h.deps.Router.Keys.SetMonthlyBudget(r.Context(), body.KeyID, body.BudgetUSD); err != nil {
		if errors.Is(err, router.ErrKeyNotFound) {
			writeErr(w, http.StatusNotFound, "not_found", "api key not found")
			return
		}
		writeErr(w, http.StatusBadGateway, "store_unavailable", "key store unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"key_id": body.KeyID, "monthly_budget_usd": body.BudgetUSD})
}

// captures lists decrypted opt-in captures. It is served by the console, which
// is local-only unless CONSOLE_REMOTE is set, so prompt text never leaves the
// operator's own machine by default.
func (h *Handler) captures(w http.ResponseWriter, r *http.Request) {
	if h.deps.Router == nil || h.deps.Router.Captures == nil {
		writeErr(w, http.StatusNotImplemented, "not_configured", "capture store not configured")
		return
	}
	keyID, _ := strconv.Atoi(r.URL.Query().Get("key_id"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	list, err := h.deps.Router.Captures.List(ctx, keyID, limit)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "capture_unavailable", "captures unavailable (is CAPTURE_KEY set?)")
		return
	}
	if list == nil {
		list = []router.Capture{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"captures": list})
}

// captureConfig toggles opt-in capture and its retention for one key.
func (h *Handler) captureConfig(w http.ResponseWriter, r *http.Request) {
	if h.deps.Router == nil || h.deps.Router.Keys == nil {
		writeErr(w, http.StatusNotImplemented, "not_configured", "key store not configured")
		return
	}
	var body struct {
		KeyID         int  `json:"key_id"`
		Enabled       bool `json:"enabled"`
		RetentionDays int  `json:"retention_days"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}
	if body.KeyID <= 0 {
		writeErr(w, http.StatusBadRequest, "bad_request", "key_id is required")
		return
	}
	if body.RetentionDays <= 0 {
		body.RetentionDays = 30
	}
	if body.RetentionDays > 3650 {
		writeErr(w, http.StatusBadRequest, "bad_request", "retention_days must be <= 3650")
		return
	}
	if err := h.deps.Router.Keys.SetCapture(r.Context(), body.KeyID, body.Enabled, body.RetentionDays); err != nil {
		if errors.Is(err, router.ErrKeyNotFound) {
			writeErr(w, http.StatusNotFound, "not_found", "api key not found")
			return
		}
		writeErr(w, http.StatusBadGateway, "store_unavailable", "key store unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"key_id": body.KeyID, "capture_enabled": body.Enabled, "retention_days": body.RetentionDays,
	})
}

func (h *Handler) shadow(w http.ResponseWriter, r *http.Request) {
	if h.deps.Router == nil || h.deps.Router.ShadowStore == nil {
		writeJSON(w, http.StatusOK, router.ShadowPromotionSummary{
			Enabled:     h.deps.Router != nil && h.deps.Router.ShadowRate > 0,
			Autopromote: h.deps.Router != nil && h.deps.Router.ShadowAutopromote,
			SampleRate: func() float64 {
				if h.deps.Router == nil {
					return 0
				}
				return h.deps.Router.ShadowRate
			}(),
			ByTaskType: []router.ShadowTaskStat{},
			Recent:     []router.ShadowResult{},
		})
		return
	}
	byType, err := h.deps.Router.ShadowStore.ShadowByTaskType(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, "shadow_unavailable", "shadow store unavailable")
		return
	}
	recent, err := h.deps.Router.ShadowStore.ListShadow(r.Context(), 20)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "shadow_unavailable", "shadow store unavailable")
		return
	}
	if byType == nil {
		byType = []router.ShadowTaskStat{}
	}
	if recent == nil {
		recent = []router.ShadowResult{}
	}
	total := 0
	for _, t := range byType {
		total += t.N
	}
	writeJSON(w, http.StatusOK, router.ShadowPromotionSummary{
		Enabled:     h.deps.Router.ShadowRate > 0,
		Autopromote: h.deps.Router.ShadowAutopromote,
		SampleRate:  h.deps.Router.ShadowRate,
		Total:       total,
		ByTaskType:  byType,
		Recent:      recent,
	})
}

func (h *Handler) evalStatus(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	st := h.evalLast
	st.Running = h.evalBusy
	cancel := h.evalCancel
	h.mu.Unlock()
	// Compute progress and ETA from the store if a run is active.
	if st.Running && st.Golden != "" {
		ctx, c := context.WithTimeout(r.Context(), 5*time.Second)
		defer c()
		runs, err := h.deps.Store.EvalRuns(ctx, st.Golden, 1)
		if err == nil && len(runs) > 0 {
			run := runs[0]
			if run.Total > 0 {
				st.Progress = fmt.Sprintf("%d/%d", run.Judged, run.Total)
				// ETA: simple linear estimate
				elapsed := time.Since(st.StartedAt)
				if run.Judged > 0 {
					perPair := elapsed / time.Duration(run.Judged)
					remaining := time.Duration(run.Total-run.Judged) * perPair
					st.ETA = remaining.Round(time.Second).String()
				}
			}
		}
	}
	_ = cancel
	writeJSON(w, http.StatusOK, st)
}

// evalRun starts one suite run in the background; a second request while one is running
// gets 409 rather than a second judge storm on the same GPU.
func (h *Handler) evalRun(w http.ResponseWriter, r *http.Request) {
	if h.deps.RunEval == nil {
		writeErr(w, http.StatusNotImplemented, "not_configured", "eval runner not configured")
		return
	}
	var body struct {
		Golden string `json:"golden_version"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.Golden == "" {
		body.Golden = h.deps.GoldenVersion
	}
	h.mu.Lock()
	if h.evalBusy {
		h.mu.Unlock()
		writeErr(w, http.StatusConflict, "eval_running", "an eval run is already in progress")
		return
	}
	// Multi-replica: acquire a DB advisory lock to prevent concurrent eval runs.
	if h.deps.Store != nil {
		acquired, err := h.deps.Store.TryEvalLock(r.Context())
		if err == nil && !acquired {
			h.mu.Unlock()
			writeErr(w, http.StatusConflict, "eval_running", "an eval run is already in progress on another replica")
			return
		}
	}
	h.evalBusy = true
	h.evalLast = evalStatus{Running: true, StartedAt: time.Now(), Golden: body.Golden}
	h.mu.Unlock()
	go func(golden string) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour) // scoreOnce applies its own EVAL_TIMEOUT
		h.mu.Lock()
		h.evalCancel = cancel
		h.mu.Unlock()
		defer cancel()
		err := h.deps.RunEval(ctx, golden)
		h.mu.Lock()
		h.evalBusy = false
		if h.deps.Store != nil {
			h.deps.Store.ReleaseEvalLock(ctx)
		}
		h.evalCancel = nil
		h.evalLast.Running = false
		h.evalLast.FinishedAt = time.Now()
		if err != nil {
			h.evalLast.Error = err.Error()
			log.Printf("console: eval run failed: %v", err)
		}
		h.mu.Unlock()
	}(body.Golden)
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "started", "golden_version": body.Golden})
}

func (h *Handler) evalCancelRun(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	cancel := h.evalCancel
	busy := h.evalBusy
	h.mu.Unlock()
	if !busy || cancel == nil {
		writeErr(w, http.StatusConflict, "no_eval_running", "no eval run in progress")
		return
	}
	cancel()
	writeJSON(w, http.StatusOK, map[string]any{"status": "cancelled"})
}

func (h *Handler) workflows(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	wfs, err := h.deps.Store.Workflows(ctx, limitParam(r, 20, 200))
	if err != nil {
		writeErr(w, http.StatusBadGateway, "store_unavailable", "workflow store unavailable")
		return
	}
	if wfs == nil {
		wfs = []Workflow{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"workflows": wfs})
}

func (h *Handler) startWorkflow(w http.ResponseWriter, r *http.Request) {
	if h.deps.StartWorkflow == nil {
		writeErr(w, http.StatusNotImplemented, "not_configured", "workflow runner not configured")
		return
	}
	var body struct {
		Input    string `json:"input"`
		Verifier string `json:"verifier"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if strings.TrimSpace(body.Input) == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "input is required")
		return
	}
	id, err := h.deps.StartWorkflow(r.Context(), body.Input, body.Verifier)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "workflow_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"id": id, "status": "running"})
}

var ErrNotFound = errors.New("workflow not found")

func (h *Handler) conversations(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	convs, err := h.deps.Store.Conversations(ctx, limitParam(r, 20, 200))
	if err != nil {
		writeErr(w, http.StatusBadGateway, "store_unavailable", "conversation store unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"conversations": convs})
}

func (h *Handler) createConversation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
		Model string `json:"model"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	id, err := h.deps.Store.CreateConversation(ctx, strings.TrimSpace(body.Title), strings.TrimSpace(body.Model))
	if err != nil {
		writeErr(w, http.StatusBadGateway, "store_unavailable", "conversation store unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (h *Handler) convMessages(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	msgs, err := h.deps.Store.ConversationMessages(ctx, r.PathValue("id"), limitParam(r, 500, 5000))
	if errors.Is(err, ErrConvNotFound) {
		writeErr(w, http.StatusNotFound, "conversation_not_found", "no conversation with that id")
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadGateway, "store_unavailable", "conversation store unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

func (h *Handler) appendMessage(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Role             string `json:"role"`
		Content          string `json:"content"`
		Model            string `json:"model"`
		TraceID          string `json:"trace_id"`
		PromptTokens     int    `json:"prompt_tokens"`
		CompletionTokens int    `json:"completion_tokens"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	body.Role = strings.TrimSpace(body.Role)
	if body.Role != "user" && body.Role != "assistant" {
		writeErr(w, http.StatusBadRequest, "bad_request", "role must be user or assistant")
		return
	}
	if strings.TrimSpace(body.Content) == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "content is required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	err := h.deps.Store.AppendMessage(ctx, r.PathValue("id"), Message{
		Role: body.Role, Content: body.Content, Model: strings.TrimSpace(body.Model),
		TraceID:      strings.TrimSpace(body.TraceID),
		PromptTokens: body.PromptTokens, CompletionTokens: body.CompletionTokens,
	})
	if errors.Is(err, ErrConvNotFound) {
		writeErr(w, http.StatusNotFound, "conversation_not_found", "no conversation with that id")
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadGateway, "store_unavailable", "conversation store unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "stored"})
}

func (h *Handler) deleteConversation(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if err := h.deps.Store.DeleteConversation(ctx, r.PathValue("id")); err != nil {
		if errors.Is(err, ErrConvNotFound) {
			writeErr(w, http.StatusNotFound, "conversation_not_found", "no conversation with that id")
			return
		}
		writeErr(w, http.StatusBadGateway, "store_unavailable", "conversation store unavailable")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) resumeWorkflow(w http.ResponseWriter, r *http.Request) {
	if h.deps.ResumeWork == nil {
		writeErr(w, http.StatusNotImplemented, "not_configured", "workflow runner not configured")
		return
	}
	id := r.PathValue("id")
	if err := h.deps.ResumeWork(r.Context(), id); err != nil {
		if errors.Is(err, ErrNotFound) {
			writeErr(w, http.StatusNotFound, "workflow_not_found", "no workflow with that id")
			return
		}
		writeErr(w, http.StatusBadGateway, "workflow_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"id": id, "status": "resuming"})
}

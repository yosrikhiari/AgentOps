package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"tower/advisor"
	"tower/audit"
	"tower/evals"
	"tower/gpu"
	"tower/router"
	"tower/tracker"
)

func runMigrate(dsn string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close(ctx)
	// Advisory lock: two concurrent `--migrate` processes (or a migrate racing a
	// boot schema check) must not both run Migrate. pg_advisory_lock blocks until
	// the lock is free; the session-level lock is released on close/defer.
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(0x746f776572)`); err != nil {
		log.Fatalf("migrate: advisory lock: %v", err)
	}
	defer func() { _, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock(0x746f776572)`) }()
	n, err := evals.Migrate(ctx, pgAdapter{conn}, pgAdapter{conn}, "migrations")
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("migrations: applied %d new file(s)", n)
}

// checkSchema verifies at boot that every migration shipped with this binary has
// been applied. A missing migration means the operator has not run --migrate (or
// ran an older binary); serving on a half-migrated schema is worse than refusing
// to start. Returns nil when the schema is current or when the migrations
// directory cannot be found (nothing to compare against).
func checkSchema(pool *pgxpool.Pool) error {
	files, err := filepath.Glob(filepath.Join("migrations", "*.sql"))
	if err != nil {
		return err
	}
	if len(files) == 0 {
		log.Printf("schema check: no migrations directory found; skipping")
		return nil
	}
	expected := map[string]bool{}
	for _, f := range files {
		expected[filepath.Base(f)] = true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := pool.Query(ctx, `SELECT filename FROM schema_migrations`)
	if err != nil {
		// Table missing or DB unreachable: treat as "not migrated".
		return fmt.Errorf("schema_migrations unreadable (%v); run: tower --migrate", err)
	}
	defer rows.Close()
	applied := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		applied[name] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var missing []string
	for name := range expected {
		if !applied[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("schema out of date: missing migrations %v; run: tower --migrate", missing)
	}
	log.Printf("schema check: %d migration(s) applied", len(applied))
	return nil
}

func evalThreshold() float64 {
	raw := strings.TrimSpace(os.Getenv("EVAL_THRESHOLD"))
	if raw == "" {
		return 0.7
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0.7
	}
	return v
}

func queryDrift(db pgDB, goldenVersion string, threshold float64) (any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rep, err := evals.DriftReportFor(ctx, pgAdapter{db}, goldenVersion, threshold)
	if err != nil {
		return nil, err
	}
	return rep, nil
}

// withConn runs fn on one short-lived connection — the CLI shape (connect, do, exit).
func withConn(dsn string, timeout time.Duration, fn func(ctx context.Context, conn *pgx.Conn) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	return fn(ctx, conn)
}

// runRouteReplay prints the decision mix recorded by Phase 0. It deliberately does not
// print a quality number: AIQ/PGR need per-(query, model) outcomes, which Phase 1 records
// in shadow mode. Claiming a router beats random before that data exists is exactly the
// mistake the 2026 audit found in commercial routers.
func runRouteReplay(dsn, window, fastModel string) {
	d, err := time.ParseDuration(window)
	if err != nil || d <= 0 {
		d = 720 * time.Hour
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close(ctx)

	rows, err := conn.Query(ctx,
		`SELECT intent, tier, count(*)::int,
		        round(avg(intent_confidence)::numeric, 2)::float8,
		        round(avg(difficulty)::numeric, 2)::float8
		 FROM route_decisions
		 WHERE created_at >= now() - make_interval(secs => $1)
		 GROUP BY intent, tier ORDER BY count(*) DESC`, d.Seconds())
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	log.Printf("route replay: last %s, policy %s", window, router.PolicyHeuristicV0)
	log.Printf("  %-10s %-8s %7s %6s %6s", "intent", "tier", "count", "conf", "diff")
	var total int
	for rows.Next() {
		var intent, tier string
		var n int
		var conf, diff float64
		if err := rows.Scan(&intent, &tier, &n, &conf, &diff); err != nil {
			log.Fatal(err)
		}
		total += n
		log.Printf("  %-10s %-8s %7d %6.2f %6.2f", intent, tier, n, conf, diff)
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
	if total == 0 {
		log.Print("  no decisions in the window — send a few requests first")
		return
	}
	var fast, quality, explicit, sensitive, fellBack, failed int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FILTER (WHERE tier = 'fast')::int,
		        count(*) FILTER (WHERE tier = 'quality')::int,
		        count(*) FILTER (WHERE reason = 'explicit-model')::int,
		        count(*) FILTER (WHERE sensitive)::int,
		        count(*) FILTER (WHERE fallback)::int,
		        count(*) FILTER (WHERE failed)::int
		 FROM route_decisions WHERE created_at >= now() - make_interval(secs => $1)`,
		d.Seconds()).Scan(&fast, &quality, &explicit, &sensitive, &fellBack, &failed); err != nil {
		log.Fatal(err)
	}
	pct := func(n int) int { return n * 100 / total }
	log.Printf("  mix: fast %d (%d%%), quality %d (%d%%), explicit %d, sensitive %d",
		fast, pct(fast), quality, pct(quality), explicit, sensitive)
	log.Printf("  outcomes: %d answered after a fallback, %d failed; always-fast %d%%, always-quality %d%%",
		fellBack, failed, pct(fast), pct(quality))
	log.Printf("  quality numbers: none yet — AIQ/PGR and the random-at-matched-cost comparison need Phase 1 shadow labels")

	// The ceiling: how much of the suite no router could rescue, and whether the roster
	// can even answer the routing question. Every line is either measured from a complete
	// run or says "undefined" - never a zero that reads like a measurement.
	var golden string
	var runID int
	err = conn.QueryRow(ctx,
		`SELECT id, golden_version FROM eval_runs
		 WHERE model = '' AND status = 'complete'
		   AND EXISTS (SELECT 1 FROM eval_pair_scores p WHERE p.run_id = eval_runs.id AND p.faithfulness IS NOT NULL)
		 ORDER BY created_at DESC, id DESC LIMIT 1`).Scan(&runID, &golden)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		log.Printf("  ceiling: no complete judged golden run yet — unsolvable share undefined")
	case err != nil:
		log.Fatal(err)
	default:
		var pairs, misses, noClaims, refuted int
		if err := conn.QueryRow(ctx,
			`SELECT count(*)::int,
			        count(*) FILTER (WHERE retrieval_miss)::int,
			        count(*) FILTER (WHERE NOT retrieval_miss AND claims = 0)::int,
			        count(*) FILTER (WHERE NOT retrieval_miss AND claims > 0 AND faithfulness = 0)::int
			 FROM eval_pair_scores WHERE run_id = $1`, runID).Scan(&pairs, &misses, &noClaims, &refuted); err != nil {
			log.Fatal(err)
		}
		unsolvable := misses + refuted
		log.Printf("  ceiling: %d/%d unsolvable (%d%%) on %s run %d — %d retrieval misses, %d refuted, %d no-claims. No router can rescue these",
			unsolvable, pairs, unsolvable*100/maxInt(pairs, 1), golden, runID, misses, refuted, noClaims)
	}
	// β (co-failure) and fast-optimal need per-model outcomes: the latest complete Track L
	// run for each model. Golden-answer runs are the reference, not a rung.
	if runID != 0 {
		crows, err := conn.Query(ctx,
			`WITH latest AS (
			   SELECT DISTINCT ON (model) id, model FROM eval_runs
			   WHERE golden_version = $1 AND model <> '' AND status = 'complete'
			   ORDER BY model, created_at DESC, id DESC
			 )
			 SELECT p.question, l.model, p.retrieval_miss, p.faithfulness
			 FROM latest l JOIN eval_pair_scores p ON p.run_id = l.id`, golden)
		if err != nil {
			log.Fatal(err)
		}
		var outcomes []evals.RungOutcome
		for crows.Next() {
			var o evals.RungOutcome
			var f *float64
			if err := crows.Scan(&o.Question, &o.Model, &o.Miss, &f); err != nil {
				crows.Close()
				log.Fatal(err)
			}
			if f != nil {
				o.Faithfulness = *f
			}
			outcomes = append(outcomes, o)
		}
		crows.Close()
		if err := crows.Err(); err != nil {
			log.Fatal(err)
		}
		ceil := evals.RouteCeiling(outcomes, fastModel)
		if len(ceil.Rungs) < 2 || ceil.Questions == 0 {
			log.Printf("  routing headroom: undefined — %d rung(s) with outcomes; β and fast-optimal need ≥2 models judged on the same questions (see docs/EVALS.md)", len(ceil.Rungs))
		} else {
			log.Printf("  routing headroom: %d rungs (%s), %d questions answered by all", len(ceil.Rungs), strings.Join(ceil.Rungs, ", "), ceil.Questions)
			beta := int(ceil.Beta*100 + 0.5)
			log.Printf("  beta (every rung fails): %d%% — no single-answer policy can beat %d%%", beta, 100-beta)
			log.Printf("  fast-optimal: %d%% — the fast rung is at least as good on this share", int(ceil.FastOptimal*100+0.5))
			for _, m := range ceil.Rungs {
				log.Printf("    %s mean faithfulness %.3f", m, ceil.MeanFaith[m])
			}
		}
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func runDrift(dsn, goldenVersion string, threshold float64) {
	var data any
	err := withConn(dsn, 15*time.Second, func(ctx context.Context, conn *pgx.Conn) error {
		var err error
		data, err = queryDrift(conn, goldenVersion, threshold)
		return err
	})
	if err != nil {
		log.Fatal(err)
	}
	raw, _ := json.MarshalIndent(data, "", "  ")
	log.Printf("drift %s:\n%s", goldenVersion, string(raw))
}

// runReleaseGate is the Track T pre-tag check: the last k golden-answer runs
// for a golden version must all clear today's threshold on one judge.
// Anything else prints the reason and exits 1 (log.Fatal) — no tag.
func runReleaseGate(dsn, golden string, k int, threshold float64) {
	var res evals.GateResult
	var gpuLines []string
	err := withConn(dsn, 20*time.Second, func(ctx context.Context, conn *pgx.Conn) error {
		var err error
		res, err = evals.ReleaseGate(ctx, pgAdapter{conn}, golden, k, threshold)
		if err != nil {
			return err
		}
		// What the card was doing during each run in the window. Evidence about
		// comparability, not a gate: a swap-heavy run next to a quiet one is the
		// most common way a green window still means nothing.
		gs := gpu.SQLStore{Query: gpuAdapter{pgAdapter{conn}}}
		for _, r := range res.Runs {
			sum, serr := gs.Summary(ctx, r.StartedAt, r.FinishedAt)
			switch {
			case serr != nil:
				gpuLines = append(gpuLines, fmt.Sprintf("  run %d gpu: unavailable (%v)", r.ID, serr))
			case sum.Samples == 0:
				gpuLines = append(gpuLines, fmt.Sprintf("  run %d gpu: no samples (prober off) - comparability unknown", r.ID))
			default:
				line := fmt.Sprintf("  run %d gpu: mean %.0f%% util, peak %.1f of %.1f GB",
					r.ID, sum.UtilMean, float64(sum.MemPeakBytes)/(1<<30), float64(sum.MemTotalBytes)/(1<<30))
				if sum.MaxTempC > 0 {
					line += fmt.Sprintf(", peak %.0fC", sum.MaxTempC)
				}
				line += fmt.Sprintf(", %d model swap(s)", sum.Swaps)
				if sum.Swaps > 0 {
					line += " - swaps make this run not directly comparable with a quiet one"
				}
				if sum.ThrottledSamples > 0 {
					line += fmt.Sprintf("; thermally throttled in %d/%d samples", sum.ThrottledSamples, sum.Samples)
				}
				gpuLines = append(gpuLines, line)
			}
		}
		return nil
	})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("release gate %s (k=%d):\n%s", golden, k, res.Report)
	for _, line := range gpuLines {
		log.Printf("%s", line)
	}
	if !res.Pass {
		log.Fatalf("release gate %s: not releasable", golden)
	}
}

// runJudgeAudit measures the judge itself. Every score, drift alert and release gate
// inherits this error, and until this pass nobody had measured it: a faithful
// paraphrase scoring 0.00 was the symptom, not a bad answer.
// defaultGroqModel is the cloud model used when the deployment does not name one. Groq
// retired llama-3.1-8b-instant in 2026 (404 model_not_found), so the default has to be a
// model that exists today; CLOUD_MODEL and GROQ_JUDGE_MODEL override it.
const defaultGroqModel = "openai/gpt-oss-20b"

// auditJudge builds the second judge. A cloud judge is how the audit measures agreement
// without a bigger card, so the backend is explicit rather than inferred from the name:
// a model called "llama-3.1-8b-instant" means nothing to Ollama.
func auditJudge(name, backend, ollamaURL, promptVariant string) (evals.Judge, string, error) {
	if promptVariant == "" {
		promptVariant = "v2"
	}
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "", "ollama":
		return evals.NewOllamaJudgeWithPrompt(ollamaURL, name, promptVariant), name, nil
	case "groq":
		key := strings.TrimSpace(os.Getenv("GROQ_API_KEY"))
		if key == "" {
			return nil, "", errors.New("--judge2-backend groq needs GROQ_API_KEY in the environment")
		}
		return evals.NewGroqJudgeWithPrompt(name, key, promptVariant), "groq/" + name, nil
	}
	return nil, "", fmt.Errorf("unknown judge backend %q (ollama|groq)", backend)
}

func runJudgeAudit(ollamaURL, model, model2, backend2, path, promptVariant string) {
	if model == "" {
		model = envOr("JUDGE_MODEL", "qwen3:8b")
	}
	if promptVariant == "" {
		promptVariant = "v2"
	}
	f, err := os.Open(path)
	if err != nil {
		log.Fatalf("judge audit: %v", err)
	}
	defer f.Close()
	items, err := evals.LoadAudit(f)
	if err != nil {
		log.Fatalf("judge audit: %v", err)
	}
	judges := []evals.NamedJudge{{Name: model, Judge: evals.NewOllamaJudgeWithPrompt(ollamaURL, model, promptVariant)}}
	if model2 != "" {
		judge, name, err := auditJudge(model2, backend2, ollamaURL, promptVariant)
		if err != nil {
			log.Fatalf("judge audit: %v", err)
		}
		judges = append(judges, evals.NamedJudge{Name: name, Judge: judge})
	}
	rep := evals.RunAudit(context.Background(), items, judges, true)
	log.Printf("judge audit: %d labelled items, prompt=%s (positive class = unsupported)", rep.Items, evals.JudgePromptVersion)
	log.Printf("  %-24s %3s %3s %3s %3s %5s %6s %10s %7s %7s %7s", "judge", "tp", "fp", "fn", "tn", "prec", "recall", "false-alrm", "lflip", "dflip", "stable")
	for _, j := range rep.Judges {
		flips := "n/a"
		if j.FlipComparable > 0 {
			flips = fmt.Sprintf("%d/%d", j.Flips, j.FlipComparable)
		}
		dflips := "n/a"
		if j.FlipComparable > 0 {
			dflips = fmt.Sprintf("%d/%d", j.DecisionFlips, j.FlipComparable)
		}
		log.Printf("  %-24s %3d %3d %3d %3d %5.2f %6.2f %10.2f %7s %7s %6.2f",
			j.Judge, j.TP, j.FP, j.FN, j.TN, j.Precision(), j.Recall(), j.FalseAlarmRate(), flips, dflips, j.StableRate())
		if j.Errors > 0 {
			log.Printf("  %-24s %d call(s) returned no verdict (counted as errors, not agreement): %s", j.Judge, j.Errors, j.FirstError)
		}
		if len(j.FlipIDs) > 0 {
			log.Printf("  %-24s moved on reorder: %s", j.Judge, strings.Join(j.FlipIDs, ", "))
		}
	}
	if rep.Agreement != nil {
		log.Printf("  agreement: n=%d kappa=%.2f", rep.Agreement.Pairs, rep.Agreement.Kappa)
	} else {
		log.Printf("  agreement: single judge - pass --judge2-model to measure it")
	}
	total := 0
	for _, j := range rep.Judges {
		total += j.Verdicts()
	}
	if total == 0 {
		log.Printf("judge audit: no verdicts at all - is %q pulled and Ollama reachable at %s?", model, ollamaURL)
		os.Exit(2)
	}
	if v := evals.AuditVerdict(rep, 0.80, 0.20, 0.10); !v.Pass {
		log.Printf("FAIL: %s", strings.Join(v.Reasons, "; "))
		os.Exit(1)
	}
	log.Printf("PASS: recall >= 0.80, false-alarm <= 0.20, decision flips <= 0.10 over %d items. n is small - read the table, not just the verdict.", rep.Items)
}

func latestEvalScore(db pgDB, goldenVersion string) (float64, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rep, err := evals.DriftReportFor(ctx, pgAdapter{db}, goldenVersion, evalThreshold())
	if err != nil || rep.Runs == 0 {
		return 0, false
	}
	return rep.ScoreNow, true
}

func queryTrace(db pgDB, traceID string) (any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ad := trackerAdapter{pgAdapter{db}}
	store := tracker.SQLStore{Exec: ad, Query: ad}
	spans, err := store.ListSpans(ctx, traceID)
	if err != nil {
		return nil, err
	}
	if len(spans) == 0 {
		return nil, tracker.ErrTraceNotFound
	}
	gpuStore := gpu.SQLStore{Query: gpuAdapter{pgAdapter{db}}}
	out := traceJSON(ctx, traceID, spans, func(ctx context.Context, at time.Time) (gpu.Sample, bool, error) {
		return gpuStore.Nearest(ctx, at, 15*time.Second)
	})
	// Surface outcome verification if this trace is a workflow.
	var verified sql.NullBool
	var verifierOut string
	var verifiedAt sql.NullTime
	if err := db.QueryRow(ctx, `SELECT verified, verifier_output, verified_at FROM workflows WHERE id = $1`, traceID).Scan(&verified, &verifierOut, &verifiedAt); err == nil {
		if verified.Valid {
			v := verified.Bool
			out["verified"] = &v
		}
		if verifierOut != "" {
			out["verifier_output"] = verifierOut
		}
		if verifiedAt.Valid {
			out["verified_at"] = verifiedAt.Time.Format(time.RFC3339)
		}
	}
	return out, nil
}

// traceJSON is the /v1/traces/{id} body. The GPU sample is the one nearest the
// first span's start — correlation, not attribution: nvidia-smi sees one ollama
// process, so nothing here claims a request owned the card. When no sample is
// in the window the keys are absent, because "unmeasured" and "0%" are different
// facts and only one of them is a reading. ctx is the caller's 10 s bound, so a
// wedged sample query cannot outlive the request.
func traceJSON(ctx context.Context, traceID string, spans []tracker.Span, near func(context.Context, time.Time) (gpu.Sample, bool, error)) map[string]any {
	out := map[string]any{"trace_id": traceID, "spans": spans}
	if len(spans) == 0 || near == nil {
		return out
	}
	// A dead gpu_samples table must not cost you the trace you came to read.
	if s, ok, err := near(ctx, spans[0].StartedAt); err == nil && ok {
		out["gpu"] = s
		out["gpu_ok"] = true
	}
	return out
}

type spanRecord struct {
	traceID, spanID, parentID, name, attrs string
	at                                     time.Time
}

// spanWriter drains router spans to Postgres on one goroutine, in emit order, off the
// request path. A dead database costs the request nothing; a full queue drops spans
// (counted) rather than blocking a chat.
type spanWriter struct {
	db      pgDB
	queue   chan spanRecord
	dropped atomic.Uint64
	done    chan struct{}
	once    sync.Once
	// Hub, when set, receives every span for live viewers. Lossy by design:
	// a slow browser drops spans there; the queue above is unaffected.
	Hub *eventHub
	// Exporter, when set, also ships each span over OTLP. Off the request path and
	// lossy, like the database write.
	Exporter *otlpExporter
}

// otlpExporter batches spans to an OTLP/HTTP collector. Strictly lossy: a collector that
// is down must never slow a chat, and Postgres remains the source of truth. The endpoint is
// the full traces URL (e.g. http://localhost:4318/v1/traces); empty disables export.
type otlpExporter struct {
	endpoint string
	client   *http.Client
	queue    chan tracker.ExportedSpan
	sent     atomic.Uint64
	dropped  atomic.Uint64
	done     chan struct{}
	once     sync.Once
}

func newOTLPExporter(endpoint string) *otlpExporter {
	e := &otlpExporter{
		endpoint: endpoint,
		client:   &http.Client{Timeout: 3 * time.Second},
		queue:    make(chan tracker.ExportedSpan, 1024),
		done:     make(chan struct{}),
	}
	go e.loop()
	return e
}

// Add hands one span to the exporter. It never blocks: the queue drops and counts, and the
// store's redaction runs again here because an exporter is a new surface.
func (e *otlpExporter) Add(rec spanRecord) {
	var attrs map[string]any
	if err := json.Unmarshal([]byte(tracker.RedactAttrs(rec.attrs)), &attrs); err != nil {
		e.dropped.Add(1)
		return
	}
	span := tracker.ExportedSpan{TraceID: rec.traceID, SpanID: rec.spanID, ParentID: rec.parentID, Name: rec.name, At: rec.at, Attrs: attrs}
	select {
	case e.queue <- span:
	default:
		e.dropped.Add(1)
	}
}

func (e *otlpExporter) loop() {
	defer close(e.done)
	batch := make([]tracker.ExportedSpan, 0, 64)
	tick := time.NewTimer(time.Hour)
	if !tick.Stop() {
		<-tick.C
	}
	defer tick.Stop()
	for {
		select {
		case span, ok := <-e.queue:
			if !ok {
				e.flush(batch)
				return
			}
			batch = append(batch, span)
			if len(batch) >= 64 {
				e.flush(batch)
				batch = batch[:0]
				continue
			}
			if len(batch) == 1 {
				tick.Reset(250 * time.Millisecond)
			}
		case <-tick.C:
			e.flush(batch)
			batch = batch[:0]
		}
	}
}

func (e *otlpExporter) flush(batch []tracker.ExportedSpan) {
	if len(batch) == 0 {
		return
	}
	body, err := tracker.OTLPPayload(batch, "tower")
	if err != nil {
		e.dropped.Add(uint64(len(batch)))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, strings.NewReader(string(body)))
	if err != nil {
		e.dropped.Add(uint64(len(batch)))
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.client.Do(req)
	if err != nil {
		if e.dropped.Add(uint64(len(batch))) == uint64(len(batch)) {
			log.Printf("otlp export: first failure (later ones are silent): %v", err)
		}
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	// Retry on 5xx with backoff.
	if resp.StatusCode >= 500 {
		for attempt := 1; attempt <= 3; attempt++ {
			time.Sleep(time.Duration(attempt) * time.Second)
			ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
			req2, err := http.NewRequestWithContext(ctx2, http.MethodPost, e.endpoint, strings.NewReader(string(body)))
			if err != nil {
				cancel2()
				break
			}
			req2.Header.Set("Content-Type", "application/json")
			resp2, err := e.client.Do(req2)
			if err != nil {
				cancel2()
				continue
			}
			_, _ = io.Copy(io.Discard, resp2.Body)
			resp2.Body.Close()
			cancel2()
			if resp2.StatusCode < 500 {
				return
			}
		}
		e.dropped.Add(uint64(len(batch)))
		log.Printf("otlp export: 5xx after retries, dropping %d spans", len(batch))
	}
	if resp.StatusCode/100 != 2 {
		e.dropped.Add(uint64(len(batch)))
		return
	}
	e.sent.Add(uint64(len(batch)))
}

// Status reports the exporter's queue depth and counters for the /v1/otlp/status
// endpoint. QueueLen is a snapshot of a buffered channel and is safe to read.
func (e *otlpExporter) Status() map[string]any {
	if e == nil {
		return map[string]any{"enabled": false}
	}
	return map[string]any{
		"enabled":  true,
		"endpoint": e.endpoint,
		"queued":   len(e.queue),
		"capacity": cap(e.queue),
		"sent":     e.sent.Load(),
		"dropped":  e.dropped.Load(),
	}
}

// Close stops accepting spans, flushes what is queued, and returns after timeout.
func (e *otlpExporter) Close(timeout time.Duration) {
	e.once.Do(func() { close(e.queue) })
	select {
	case <-e.done:
	case <-time.After(timeout):
		log.Printf("otlp export: %d spans still queued at shutdown", len(e.queue))
	}
}

func newSpanWriter(db pgDB) *spanWriter {
	w := &spanWriter{db: db, queue: make(chan spanRecord, 1024), done: make(chan struct{})}
	go w.loop()
	return w
}

// Close stops accepting spans, drains the queue and returns once the last one is written
// (or after timeout). Called on graceful shutdown so in-flight traces are not lost.
func (w *spanWriter) Close(timeout time.Duration) {
	w.once.Do(func() { close(w.queue) })
	select {
	case <-w.done:
	case <-time.After(timeout):
		log.Printf("span sink: %d spans still queued at shutdown", len(w.queue))
	}
}

func (w *spanWriter) loop() {
	defer close(w.done)
	for rec := range w.queue {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, err := w.db.Exec(ctx,
			`INSERT INTO spans (trace_id, span_id, parent_id, name, attrs, started_at) VALUES ($1, $2, $3, $4, $5::jsonb, $6) ON CONFLICT (trace_id, span_id) DO NOTHING`,
			rec.traceID, rec.spanID, rec.parentID, rec.name, rec.attrs, rec.at)
		cancel()
		if err != nil && w.dropped.Add(1) == 1 {
			log.Printf("span sink: first write failure (later ones are silent): %v", err)
		}
		if w.Hub != nil {
			w.Hub.Publish(rec) // live view even when the database is down
		}
		if w.Exporter != nil {
			w.Exporter.Add(rec)
		}
	}
}

// decisionWriter drains routing decisions to Postgres on one goroutine, off the request
// path. Same contract as spanWriter: a dead database costs the request nothing, a full
// queue drops the decision and counts it.
type decisionWriter struct {
	db      pgDB
	queue   chan router.Decision
	dropped atomic.Uint64
	done    chan struct{}
	once    sync.Once
}

func newDecisionWriter(db pgDB) *decisionWriter {
	w := &decisionWriter{db: db, queue: make(chan router.Decision, 512), done: make(chan struct{})}
	go w.loop()
	return w
}

func (w *decisionWriter) Close(timeout time.Duration) {
	w.once.Do(func() { close(w.queue) })
	select {
	case <-w.done:
	case <-time.After(timeout):
		log.Printf("decision sink: %d decisions still queued at shutdown", len(w.queue))
	}
}

func (w *decisionWriter) loop() {
	defer close(w.done)
	for d := range w.queue {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, err := w.db.Exec(ctx,
			`INSERT INTO route_decisions
			 (trace_id, intent, intent_confidence, difficulty, policy, tier, reason, planned, chosen, fallback, failed, candidates, sensitive, created_at)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
			d.TraceID, string(d.Intent), d.IntentConfidence, d.Difficulty, d.Policy,
			d.Tier, d.Reason, d.Planned, d.Chosen, d.Fallback, d.Failed, d.Candidates, d.Sensitive, d.At)
		cancel()
		if err != nil && w.dropped.Add(1) == 1 {
			log.Printf("decision sink: first write failure (later ones are silent): %v", err)
		}
	}
}

func (w *decisionWriter) Sink() router.DecisionSink {
	return func(d router.Decision) {
		defer func() {
			if recover() != nil { // send on closed queue during shutdown: drop, count
				w.dropped.Add(1)
			}
		}()
		select {
		case w.queue <- d:
		default:
			w.dropped.Add(1)
		}
	}
}

func runTrace(dsn, traceID string) {
	var data any
	err := withConn(dsn, 15*time.Second, func(ctx context.Context, conn *pgx.Conn) error {
		var err error
		data, err = queryTrace(conn, traceID)
		return err
	})
	if err != nil {
		log.Fatal(err)
	}
	raw, _ := json.MarshalIndent(data, "", "  ")
	log.Printf("trace %s:\n%s", traceID, string(raw))
}

// runTrajectory prints what one workflow run did: steps, attempts, retries, and whether it
// was clean. Read-only, so it is safe against a running workflow (it will look unfinished).
func runTrajectory(dsn, workflowID string) {
	var t tracker.Trajectory
	err := withConn(dsn, 15*time.Second, func(ctx context.Context, conn *pgx.Conn) error {
		var err error
		t, err = tracker.TrajectoryFor(ctx, trackerAdapter{pgAdapter{conn}}, workflowID)
		return err
	})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("trajectory %s", t.Summary())
}

// runWorkflowRepeats measures reliability, not quality: the same input N times, then pass^k
// (the chance all k trials succeed, estimated from the clean ones). The toy workflow has no
// ground truth for its content, so "clean" means every step landed first time - which is the
// property a durable-workflow pitch actually claims.
func runWorkflowRepeats(dsn, ollamaURL, model, input string, runs int) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(runs)*10*time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("postgres dsn: %v", err)
	}
	defer pool.Close()
	store, researcher, drafter, reviewer := toyWorkflow(pool, ollamaURL, model)
	db := trackerAdapter{pgAdapter{pool}}
	clean := 0
	for i := 1; i <= runs; i++ {
		id := tracker.NewWorkflowID()
		start := time.Now()
		if _, err := tracker.RunToy(ctx, store, id, input, researcher, drafter, reviewer); err != nil {
			log.Printf("run %d/%d %s failed: %v", i, runs, id, err)
			continue
		}
		t, err := tracker.TrajectoryFor(ctx, db, id)
		if err != nil {
			log.Printf("run %d/%d %s: trajectory unavailable: %v", i, runs, id, err)
			continue
		}
		if t.Clean {
			clean++
		}
		if runID, err := tracker.RecordWorkflowRun(ctx, db, t, nil); err != nil {
			log.Printf("run %d/%d %s: failed to record trajectory: %v", i, runs, id, err)
		} else {
			log.Printf("run %d/%d %s recorded as workflow_run %d", i, runs, id, runID)
		}
		log.Printf("run %d/%d %s %s (%s)", i, runs, id, t.Summary(), time.Since(start).Round(time.Millisecond))
	}
	for k := 1; k <= runs; k++ {
		v, ok := tracker.PassK(clean, runs, k)
		if !ok {
			continue
		}
		log.Printf("pass^%d = %.3f (%d/%d runs clean)", k, v, clean, runs)
	}
	if clean == 0 {
		log.Printf("no clean runs: nothing here says the workflow is unreliable, only that none of %d finished first-try - read the per-run lines", runs)
	}
}

// runWorkflowGrade scores a workflow's final answer on a rubric and stores it. This is
// quality, not faithfulness: the workflow does not persist the chunks its researcher
// retrieved, so there is no source to check the answer against.
func runWorkflowGrade(dsn, ollamaURL, workflowID, rubric string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close(ctx)
	var question string
	if err := conn.QueryRow(ctx, `SELECT input FROM workflows WHERE id = $1`, workflowID).Scan(&question); err != nil {
		log.Fatalf("workflow %s: %v", workflowID, err)
	}
	var answer string
	err = conn.QueryRow(ctx,
		`SELECT output FROM steps WHERE workflow_id = $1 AND status = 'done' ORDER BY seq DESC LIMIT 1`,
		workflowID).Scan(&answer)
	if err != nil {
		log.Fatalf("workflow %s has no completed step to grade: %v", workflowID, err)
	}
	model := envOr("JUDGE_MODEL", "qwen3:8b")
	gen := evals.NewOllamaGenerator(ollamaURL, model)
	var score evals.RubricScore
	var promptVer string
	if rubric == "v2" {
		score, err = evals.GradeAnswerV2(ctx, gen, question, answer)
		promptVer = evals.RubricPromptVersionV2
	} else {
		score, err = evals.GradeAnswer(ctx, gen, question, answer)
		promptVer = evals.RubricPromptVersion
	}
	if err != nil {
		log.Fatalf("grade %s: %v", workflowID, err)
	}
	if score.Value == 0 {
		log.Printf("grade %s: UNSCORED - the judge returned no SCORE: 1-5 line; reason: %s", workflowID, firstLine(score.Reason))
		os.Exit(2)
	}
	if err := evals.SaveWorkflowGrade(ctx, pgAdapter{conn}, evals.WorkflowGrade{
		WorkflowID: workflowID, Judge: model, Prompt: promptVer,
		Score: score.Value, Reason: score.Reason,
	}); err != nil {
		log.Fatalf("store grade: %v", err)
	}
	log.Printf("grade %s: %d/5 by %s (%s) - %s", workflowID, score.Value, model, promptVer, firstLine(score.Reason))
}

// runWorkflowGradeAll grades all ungraded workflows on the given rubric.
func runWorkflowGradeAll(dsn, ollamaURL, rubric string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx,
		`SELECT w.id, w.input,
		        (SELECT output FROM steps WHERE workflow_id = w.id AND status = 'done' ORDER BY seq DESC LIMIT 1)
		 FROM workflows w
		 WHERE NOT EXISTS (SELECT 1 FROM workflow_grades g WHERE g.workflow_id = w.id)
		   AND w.status = 'done'
		 ORDER BY w.created_at`)
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	type wf struct {
		id     string
		input  string
		answer string
	}
	var wfs []wf
	for rows.Next() {
		var w wf
		var answer *string
		if err := rows.Scan(&w.id, &w.input, &answer); err != nil {
			log.Fatal(err)
		}
		if answer != nil {
			w.answer = *answer
		}
		if strings.TrimSpace(w.answer) != "" {
			wfs = append(wfs, w)
		}
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
	if len(wfs) == 0 {
		log.Printf("no ungraded workflows with answers")
		return
	}
	model := envOr("JUDGE_MODEL", "qwen3:8b")
	gen := evals.NewOllamaGenerator(ollamaURL, model)
	promptVer := evals.RubricPromptVersion
	gradeFn := evals.GradeAnswer
	if rubric == "v2" {
		promptVer = evals.RubricPromptVersionV2
		gradeFn = evals.GradeAnswerV2
	}
	passed, failed, skipped := 0, 0, 0
	for _, w := range wfs {
		score, err := gradeFn(ctx, gen, w.input, w.answer)
		if err != nil {
			log.Printf("grade %s: error: %v", w.id, err)
			failed++
			continue
		}
		if score.Value == 0 {
			log.Printf("grade %s: UNSCORED - %s", w.id, firstLine(score.Reason))
			skipped++
			continue
		}
		if err := evals.SaveWorkflowGrade(ctx, pgAdapter{conn}, evals.WorkflowGrade{
			WorkflowID: w.id, Judge: model, Prompt: promptVer,
			Score: score.Value, Reason: score.Reason,
		}); err != nil {
			log.Printf("grade %s: store error: %v", w.id, err)
			failed++
			continue
		}
		passed++
		log.Printf("grade %s: %d/5 - %s", w.id, score.Value, firstLine(score.Reason))
	}
	log.Printf("grade-all: %d graded, %d failed, %d unscored", passed, failed, skipped)
}

// execCommand runs a shell command and returns its combined output.
func execCommand(ctx context.Context, cmd string) (string, error) {
	return runShell(ctx, cmd)
}
func runVerifier(ctx context.Context, verifier string) (string, error) {
	vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return runShell(vctx, verifier)
}
func runShell(ctx context.Context, cmd string) (string, error) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return "", fmt.Errorf("empty command")
	}
	if len(cmd) > 4096 {
		return "", fmt.Errorf("command too long (%d > 4096)", len(cmd))
	}
	if strings.ContainsRune(cmd, 0) {
		return "", fmt.Errorf("command contains null byte")
	}
	var c *exec.Cmd
	if _, err := exec.LookPath("sh"); err == nil {
		c = exec.CommandContext(ctx, "sh", "-c", cmd)
	} else {
		c = exec.CommandContext(ctx, "cmd", "/C", cmd)
	}
	out, err := c.CombinedOutput()
	return string(out), err
}
func runWorkflowVerify(dsn, workflowID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close(ctx)
	var verifier string
	if err := conn.QueryRow(ctx, `SELECT verifier FROM workflows WHERE id = $1`, workflowID).Scan(&verifier); err != nil {
		log.Fatalf("workflow %s: %v", workflowID, err)
	}
	if verifier == "" {
		log.Printf("workflow %s has no verifier attached", workflowID)
		return
	}
	out, verr := runVerifier(ctx, verifier)
	verified := verr == nil
	if _, err := conn.Exec(ctx, `UPDATE workflows SET verified=$1, verifier_output=$2, verified_at=now() WHERE id=$3`, verified, out, workflowID); err != nil {
		log.Fatalf("store verifier result: %v", err)
	}
	if verified {
		log.Printf("verify %s: PASS - %s", workflowID, strings.TrimSpace(out))
	} else {
		log.Printf("verify %s: FAIL - %v (%s)", workflowID, verr, strings.TrimSpace(out))
		os.Exit(1)
	}
}

func runWorkflowVerifyAll(dsn string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, `SELECT id, verifier FROM workflows WHERE verifier <> '' ORDER BY created_at DESC`)
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	type wf struct {
		id       string
		verifier string
	}
	var wfs []wf
	for rows.Next() {
		var w wf
		if err := rows.Scan(&w.id, &w.verifier); err != nil {
			log.Fatal(err)
		}
		wfs = append(wfs, w)
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
	if len(wfs) == 0 {
		log.Printf("no workflows with verifiers attached")
		return
	}
	passed, failed := 0, 0
	for _, w := range wfs {
		out, verr := runVerifier(ctx, w.verifier)
		verified := verr == nil
		if _, err := conn.Exec(ctx, `UPDATE workflows SET verified=$1, verifier_output=$2, verified_at=now() WHERE id=$3`, verified, out, w.id); err != nil {
			log.Printf("workflow %s: store verifier result: %v", w.id, err)
		}
		if verified {
			passed++
			log.Printf("verify %s: PASS - %s", w.id, strings.TrimSpace(out))
		} else {
			failed++
			log.Printf("verify %s: FAIL - %v (%s)", w.id, verr, strings.TrimSpace(out))
		}
	}
	log.Printf("verify-all: %d/%d passed (%.0f%%)", passed, len(wfs), 100*float64(passed)/float64(len(wfs)))
	if failed > 0 {
		os.Exit(1)
	}
}

func firstLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}

// extraModels is the cleaned OLLAMA_MODELS list: named models a client may
// address explicitly. Path-like entries are skipped (Ollama itself uses
// OLLAMA_MODELS for its models directory — Track J).
func extraModels(fastModel, qualityModel string) []string {
	var out []string
	for _, m := range strings.Split(os.Getenv("OLLAMA_MODELS"), ",") {
		m = strings.TrimSpace(m)
		if m == "" || m == fastModel || m == qualityModel {
			continue
		}
		if strings.ContainsAny(m, `/\`) {
			log.Printf("OLLAMA_MODELS entry %q looks like a path, not a model — skipping", m)
			continue
		}
		out = append(out, m)
	}
	return out
}

// runAdvise prints the Track K static advisor report: per-model size, VRAM
// fit against the budget, presence, and the co-residency verdict. It changes
// nothing and serves nothing. The budget is the VRAM nvidia-smi reports when a
// driver answers, and docs/VRAM.md's 8 GB otherwise — the header always says
// which, because a veto on a 4 GB card and a pass on an 8 GB one are otherwise
// indistinguishable.
func runAdvise(cfg Config) {
	names := []string{cfg.FastModel, cfg.QualityModel}
	names = append(names, extraModels(cfg.FastModel, cfg.QualityModel)...)
	names = append(names, "nomic-embed-text")
	var pulled map[string]bool
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if set, err := router.NewOllamaClient(cfg.OllamaURL).PulledModels(ctx); err == nil {
		pulled = set
	} else {
		log.Printf("advise: presence unknown (%v) — reporting configured lineup", err)
	}
	budget, source := float64(advisor.BoxVRAMGB), "docs/VRAM.md"
	if s, err := gpu.NewNvidiaSMI(envOr("GPU_SMI", "nvidia-smi")).Read(ctx); err == nil && s.MemTotalBytes > 0 {
		budget, source = s.TotalGB(), "measured: "+s.Name
	}
	fmt.Print(advisor.AdviseWithBudget(names, pulled, budget, source).String())
}

// toyWorkflow builds the Researcher → Drafter → Reviewer step functions over any pgDB
// (a CLI connection or the server's pool) so the CLI and the console share one agent.
func toyWorkflow(db pgDB, ollamaURL, fastModel string) (tracker.Store, tracker.StepFunc, tracker.StepFunc, tracker.StepFunc) {
	ad := trackerAdapter{pgAdapter{db}}
	store := tracker.SQLStore{Exec: ad, Query: ad}
	embedModel := os.Getenv("EMBED_MODEL")
	if embedModel == "" {
		embedModel = "nomic-embed-text"
	}
	embedder := evals.NewEmbedder(ollamaURL, embedModel)
	client := router.NewOllamaClient(ollamaURL)
	researcher := func(ctx context.Context, q string) (string, error) {
		// Tool execution: if the input is an exec: command, run it and return
		// its output. This makes the workflow capable of mutating the environment,
		// so a verifier can check the actual outcome (not a self-report).
		if strings.HasPrefix(q, "exec:") {
			cmd := strings.TrimSpace(q[len("exec:"):])
			out, err := execCommand(ctx, cmd)
			if err != nil {
				return "", fmt.Errorf("exec %s: %w (%s)", cmd, err, strings.TrimSpace(out))
			}
			return strings.TrimSpace(out), nil
		}
		vec, err := embedder.Embed(q)
		if err != nil {
			return "", err
		}
		// Hybrid retrieval: fetch top 20 by vector similarity, then re-rank
		// combining cosine similarity with BM25 keyword scoring.
		rows, err := db.Query(ctx,
			`SELECT doc_id, hash, text, source,
			        1 - (embedding <=> $1::vector) AS vec_sim
			 FROM chunks ORDER BY embedding <=> $1::vector LIMIT 20`,
			evals.VectorLiteral(vec))
		if err != nil {
			return "", err
		}
		defer rows.Close()
		type candidate struct {
			doc, hash, text, source string
			score                   float64
		}
		var cands []candidate
		qTerms := strings.Fields(strings.ToLower(q))
		for rows.Next() {
			var c candidate
			var vecSim float64
			if err := rows.Scan(&c.doc, &c.hash, &c.text, &c.source, &vecSim); err != nil {
				return "", err
			}
			// BM25-lite: term frequency normalized by chunk length
			lower := strings.ToLower(c.text)
			tf := 0.0
			for _, term := range qTerms {
				tf += float64(strings.Count(lower, term))
			}
			bm25 := 0.0
			if len(lower) > 0 {
				bm25 = tf / (1.0 + float64(len(lower))/200.0)
			}
			c.score = 0.7*vecSim + 0.3*bm25
			cands = append(cands, c)
		}
		if err := rows.Err(); err != nil {
			return "", err
		}
		if len(cands) == 0 {
			return "no corpus context; answer from input: " + q, nil
		}
		// Sort by combined score descending (insertion sort for small N)
		for i := 1; i < len(cands); i++ {
			for j := i; j > 0 && cands[j].score > cands[j-1].score; j-- {
				cands[j], cands[j-1] = cands[j-1], cands[j]
			}
		}
		if len(cands) > 3 {
			cands = cands[:3]
		}
		var parts []string
		for _, c := range cands {
			parts = append(parts, c.text)
		}
		// Track R: budget trim
		kept, n := evals.TrimToBudget(parts, evals.DefaultBudgetTokens)
		if n > 0 {
			log.Printf("researcher: budget trimmed %d chunk(s)", n)
		}
		if len(kept) == 0 {
			return "no corpus context; answer from input: " + q, nil
		}
		return strings.Join(kept, "\n---\n"), nil
	}
	drafter := func(ctx context.Context, contextText string) (string, error) {
		// For exec: tasks, skip drafting — just pass through the command output.
		if strings.HasPrefix(contextText, "exec:") {
			return contextText, nil
		}
		text, _, err := client.Generate(ctx, fastModel, []router.Message{{Role: "user", Content: "Draft a 3-sentence brief from this context:\n" + contextText}}, 0)
		return text, err
	}
	reviewer := func(ctx context.Context, draft string) (string, error) {
		trimmed := strings.TrimSpace(draft)
		if trimmed == "" {
			return "", errEmptyDraft
		}
		// For exec: tasks, the output is the command result; approve if non-empty.
		if strings.HasPrefix(strings.TrimSpace(draft), "exec:") {
			return "approved: command executed", nil
		}
		if len(trimmed) > 800 {
			trimmed = trimmed[:800]
		}
		return "approved: " + trimmed, nil
	}
	return store, researcher, drafter, reviewer
}

func runTracker(dsn, ollamaURL, resumeID, input string, fastModel string) {
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close(ctx)
	store, researcher, drafter, reviewer := toyWorkflow(conn, ollamaURL, fastModel)
	workflowID := resumeID
	if workflowID == "" {
		workflowID = tracker.NewWorkflowID()
	}
	// Track S: the transition trail is best-effort telemetry — a failed audit
	// write is logged loudly and never aborts the workflow.
	auditLog := audit.SQLStore{Exec: pgAdapter{conn}, Query: pgAdapter{conn}}
	auditNote := func(e audit.Entry) {
		if err := auditLog.Append(ctx, e); err != nil {
			log.Printf("audit: %v", err)
		}
	}
	if resumeID == "" {
		auditNote(audit.WorkflowCreated(workflowID, "toy"))
	} else {
		auditNote(audit.WorkflowResumed(workflowID))
	}
	final, err := tracker.RunToy(ctx, store, workflowID, input, researcher, drafter, reviewer)
	if err != nil {
		auditNote(audit.WorkflowFailed(workflowID, "run_error"))
		log.Fatalf("tracker workflow %s: %v", workflowID, err)
	}
	auditNote(audit.WorkflowCompleted(workflowID))
	log.Printf("tracker workflow %s done: %.120q", workflowID, final)
}

func runDraftGolden(ollamaURL, version string) {
	genModel := os.Getenv("DRAFT_MODEL")
	if genModel == "" {
		genModel = "qwen3:8b"
	}
	chunks, err := evals.ReadClean("evals/corpus/clean")
	if err != nil {
		log.Fatal(err)
	}
	pairs, err := evals.DraftPairs(evals.NewOllamaGenerator(ollamaURL, genModel), chunks)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll("evals/golden", 0755); err != nil {
		log.Fatal(err)
	}
	fh, err := os.Create("evals/golden/" + version + "_draft.jsonl")
	if err != nil {
		log.Fatal(err)
	}
	enc := json.NewEncoder(fh)
	for _, p := range pairs {
		if err := enc.Encode(p); err != nil {
			fh.Close()
			log.Fatal(err)
		}
	}
	fh.Close()
	log.Printf("drafted %d pairs from %d chunks → evals/golden/%s_draft.jsonl", len(pairs), len(chunks), version)
}

func runFreezeGolden(version string) {
	path := "evals/golden/" + version + ".jsonl"
	raw, err := os.ReadFile(path)
	if err != nil {
		log.Fatalf("create %s from the reviewed draft first: %v", path, err)
	}
	chunks, err := evals.ReadClean("evals/corpus/clean")
	if err != nil {
		log.Fatal(err)
	}
	known := map[string]bool{}
	for _, c := range chunks {
		known[c.DocID] = true
	}
	n, err := evals.ValidateGolden(raw, known)
	if err != nil {
		log.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	if err := os.WriteFile("evals/golden/"+version+".sha256", []byte(hex.EncodeToString(sum[:])+"  "+version+".jsonl\n"), 0644); err != nil {
		log.Fatal(err)
	}
	log.Printf("frozen %s: %d pairs sha256=%s…", version, n, hex.EncodeToString(sum[:8]))
}

// runCreateKey mints an API key, stores its hash, and prints the secret exactly once.
func runCreateKey(dsn, name string, rpm int, budget int64) {
	if strings.TrimSpace(name) == "" {
		log.Fatal("--create-key needs a name")
	}
	var secret string
	err := withConn(dsn, 15*time.Second, func(ctx context.Context, conn *pgx.Conn) error {
		var err error
		secret, err = router.SQLKeyStore{Exec: pgAdapter{conn}, Query: routerAdapter{pgAdapter{conn}}}.Create(ctx, name, rpm, budget)
		return err
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("api key %q created (rpm=%d budget_tokens=%d)\n%s\n", name, rpm, budget, secret)
	fmt.Println("store it now — only its SHA-256 is kept")
}

// buildBackends wires the local Ollama backend plus cloud backends from the environment.
// CLOUD_LADDER (preferred) is a comma-separated list of name:key:url:model rungs, best
// first. When it is unset, the legacy GROQ_API_KEY / CLOUD_* variables form a single
// rung, so existing deployments keep working unchanged.
func buildBackends(cfg Config) (*router.Server, []router.Backend) {
	sharedTransport := &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 20,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	local := router.NewOllamaClient(cfg.OllamaURL)
	if local.HTTPClient != nil {
		local.HTTPClient.Transport = sharedTransport
	}
	srv := router.NewServer(cfg.FastModel, cfg.QualityModel, local)
	backends := []router.Backend{local}
	tracker := router.NewExhaustionTracker(srv.Metrics)
	srv.Exhaustion = tracker

	addCloud := func(name, key, base, model string) {
		if strings.TrimSpace(key) == "" {
			return
		}
		if strings.TrimSpace(base) == "" {
			base = "https://api.groq.com/openai/v1"
		}
		if strings.TrimSpace(name) == "" {
			name = "cloud"
		}
		if strings.TrimSpace(model) == "" {
			model = defaultGroqModel
		}
		cloud := router.NewOpenAIBackend(name, base, key)
		if cloud.HTTPClient != nil {
			cloud.HTTPClient.Transport = sharedTransport
		}
		srv.AddModel(router.ModelRef{Tier: "cloud", Model: model, Backend: cloud})
		backends = append(backends, cloud)
	}

	if ladder := os.Getenv("CLOUD_LADDER"); strings.TrimSpace(ladder) != "" {
		for _, rung := range strings.Split(ladder, ",") {
			rung = strings.TrimSpace(rung)
			if rung == "" {
				continue
			}
			// Fields are separated by "|" (URLs and model names contain colons).
			parts := strings.Split(rung, "|")
			if len(parts) != 4 {
				log.Printf("CLOUD_LADDER: skipping malformed rung %q (want name|key|url|model)", rung)
				continue
			}
			addCloud(strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]),
				strings.TrimSpace(parts[2]), strings.TrimSpace(parts[3]))
		}
	} else if key := os.Getenv("GROQ_API_KEY"); key != "" {
		model := os.Getenv("CLOUD_MODEL")
		base := os.Getenv("CLOUD_BASE_URL")
		name := os.Getenv("CLOUD_BACKEND_NAME")
		addCloud(name, key, base, model)
	}
	// OLLAMA_MODELS: extra local models a client may name explicitly (`"model": "qwen2.5:3b-instruct"`).
	// A multi-agent client places different roles on different models; without this the
	// gateway would answer unknown_model for anything but the two tier models.
	for _, m := range extraModels(cfg.FastModel, cfg.QualityModel) {
		srv.AddModel(router.ModelRef{Tier: "local", Model: m, Backend: local})
	}
	// ROUTER_POLICY: "heuristic" (default) uses ClassifyThread; "learned" asks a
	// small local model to classify the tier, falling back to the heuristic on
	// error/timeout. Only meaningful when Ollama is reachable.
	if w := strings.TrimSpace(os.Getenv("ROUTER_WEIGHTS")); w != "" {
		if clf := router.LearnedClassifier(w); clf != nil {
			srv.RouterPolicy = "learned"
			srv.Classifier = clf
			log.Printf("router policy: learned (weights %s)", w)
		} else {
			log.Printf("router policy: learned weights %q unreadable; falling back to heuristic", w)
			srv.RouterPolicy = "heuristic"
		}
	} else if strings.EqualFold(strings.TrimSpace(os.Getenv("ROUTER_POLICY")), "learned") {
		cm := strings.TrimSpace(os.Getenv("ROUTER_CLASSIFIER_MODEL"))
		if cm == "" {
			cm = cfg.FastModel
		}
		srv.RouterPolicy = "learned"
		srv.Classifier = router.OllamaClassifier(local, cm)
		log.Printf("router policy: learned (classifier model %s)", cm)
		// Pre-warm the classifier model so the first real request doesn't pay
		// the cold-load penalty (several seconds on a 4 GB card).
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			if _, _, err := srv.Classifier(ctx, "warmup"); err != nil {
				log.Printf("classifier warmup: %v (first request may be slow)", err)
			} else {
				log.Printf("classifier warmup: ok")
			}
		}()
	} else {
		srv.RouterPolicy = "heuristic"
	}
	if kws := os.Getenv("SENSITIVE_KEYWORDS"); kws != "" {
		srv.SensitiveKeywords = strings.Split(strings.ToLower(kws), ",")
	}
	if t := os.Getenv("REQUEST_TIMEOUT"); t != "" {
		if d, err := time.ParseDuration(t); err == nil && d > 0 {
			srv.RequestTimeout = d
		}
	}
	return srv, backends
}

func runScore(dsn, ollamaURL, goldenPath, goldenVersion, scoreModel string) {
	if err := scoreOnce(dsn, ollamaURL, goldenPath, goldenVersion, scoreModel); err != nil {
		log.Fatal(err)
	}
}

// runExportRoutingData writes route_decisions rows as JSONL to path. Joined with
// nothing on the prompt side (prompts are never stored, ADR-0010): the export
// carries labels and model names only, so a trainer can derive counts but not
// text. ml/train_router.py turns the JSONL into models/router-weights.json.
func runExportRoutingData(dsn, path string) {
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		log.Fatalf("export: %v", err)
	}
	defer conn.Close(context.Background())
	rows, err := conn.Query(context.Background(),
		`SELECT trace_id, intent, intent_confidence, difficulty, policy, tier, reason,
		        planned, chosen, fallback, failed, candidates, sensitive, created_at
		 FROM route_decisions ORDER BY id`)
	if err != nil {
		log.Fatalf("export: %v", err)
	}
	defer rows.Close()
	f, err := os.Create(path)
	if err != nil {
		log.Fatalf("export: %v", err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	n := 0
	for rows.Next() {
		var r struct {
			TraceID    string    `json:"trace_id"`
			Intent     string    `json:"intent"`
			Confidence float64   `json:"intent_confidence"`
			Difficulty float64   `json:"difficulty"`
			Policy     string    `json:"policy"`
			Tier       string    `json:"tier"`
			Reason     string    `json:"reason"`
			Planned    string    `json:"planned"`
			Chosen     string    `json:"chosen"`
			Fallback   bool      `json:"fallback"`
			Failed     bool      `json:"failed"`
			Candidates []string  `json:"candidates"`
			Sensitive  bool      `json:"sensitive"`
			CreatedAt  time.Time `json:"created_at"`
		}
		if err := rows.Scan(&r.TraceID, &r.Intent, &r.Confidence, &r.Difficulty, &r.Policy, &r.Tier, &r.Reason, &r.Planned, &r.Chosen, &r.Fallback, &r.Failed, &r.Candidates, &r.Sensitive, &r.CreatedAt); err != nil {
			log.Fatalf("export: %v", err)
		}
		if err := enc.Encode(r); err != nil {
			log.Fatalf("export: %v", err)
		}
		n++
	}
	log.Printf("exported %d route decisions to %s", n, path)
}

func runExportEvals(dsn, path string) {
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		log.Fatalf("export: %v", err)
	}
	defer conn.Close(context.Background())
	rows, err := conn.Query(context.Background(),
		`SELECT r.id, r.golden_version, r.judge_model, r.score, r.status,
		        p.question, p.faithfulness, p.precision, p.recall, p.retrieval_miss
		 FROM eval_runs r
		 LEFT JOIN eval_pair_scores p ON p.run_id = r.id
		 WHERE r.status = 'complete'
		 ORDER BY r.id, p.question`)
	if err != nil {
		log.Fatalf("export: %v", err)
	}
	defer rows.Close()
	f, err := os.Create(path)
	if err != nil {
		log.Fatalf("export: %v", err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	n := 0
	for rows.Next() {
		var id int
		var golden, judge, status string
		var score float64
		var q *string
		var faith *float64
		var prec, rec *float64
		var miss *bool
		if err := rows.Scan(&id, &golden, &judge, &score, &status, &q, &faith, &prec, &rec, &miss); err != nil {
			log.Fatalf("export: %v", err)
		}
		if q == nil {
			continue
		}
		entry := map[string]any{
			"test_id":        fmt.Sprintf("eval-%d", id),
			"golden_version": golden,
			"judge":          judge,
			"score":          score,
			"question":       *q,
			"faithfulness":   faith,
			"precision":      prec,
			"recall":         rec,
			"retrieval_miss": miss,
		}
		if err := enc.Encode(entry); err != nil {
			log.Fatalf("export: %v", err)
		}
		n++
	}
	if err := rows.Err(); err != nil {
		log.Fatalf("export: %v", err)
	}
	log.Printf("exported %d eval pairs to %s (Promptfoo-compatible JSONL)", n, path)
}

type promptfooOut struct {
	ID       string   `json:"id"`
	Question string   `json:"question"`
	Answer   string   `json:"answer"`
	DocIDs   []string `json:"doc_ids"`
	Source   string   `json:"source"`
}

func runImportPromptfoo(in, out string) {
	raw, err := os.ReadFile(in)
	if err != nil {
		log.Fatalf("import-promptfoo: read %s: %v", in, err)
	}
	tests, err := parsePromptfooTests(raw)
	if err != nil {
		log.Fatalf("import-promptfoo: %v", err)
	}
	if len(tests) == 0 {
		log.Fatal("import-promptfoo: no tests found")
	}
	if err := os.MkdirAll(filepath.Dir(out), 0755); err != nil {
		log.Fatalf("import-promptfoo: mkdir: %v", err)
	}
	f, err := os.Create(out)
	if err != nil {
		log.Fatalf("import-promptfoo: create %s: %v", out, err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	written := 0
	for i, tc := range tests {
		q, a, docs := promptfooCase(tc)
		if strings.TrimSpace(q) == "" {
			continue
		}
		if len(docs) == 0 {
			docs = []string{"promptfoo"}
		}
		if strings.TrimSpace(a) == "" {
			a = "Imported from promptfoo; answer not provided."
		}
		rec := promptfooOut{
			ID:       fmt.Sprintf("promptfoo-%d", i+1),
			Question: q,
			Answer:   a,
			DocIDs:   docs,
			Source:   "promptfoo",
		}
		if err := enc.Encode(rec); err != nil {
			log.Fatalf("import-promptfoo: write: %v", err)
		}
		written++
	}
	if written == 0 {
		log.Fatal("import-promptfoo: no importable cases (missing question/input)")
	}
	log.Printf("imported %d promptfoo cases from %s → %s", written, in, out)
}

func parsePromptfooTests(raw []byte) ([]map[string]any, error) {
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		y, yerr := parseSimpleYAML(string(raw))
		if yerr != nil {
			return nil, fmt.Errorf("parse JSON/YAML: json: %v; yaml: %v", err, yerr)
		}
		parsed = y
	}
	switch v := parsed.(type) {
	case []any:
		return mapsFromAnySlice(v), nil
	case map[string]any:
		if tests, ok := v["tests"]; ok {
			if arr, ok := tests.([]any); ok {
				return mapsFromAnySlice(arr), nil
			}
		}
		// Some promptfoo files may use cases/scenarios; be pragmatic.
		for _, k := range []string{"cases", "scenarios", "evals"} {
			if tests, ok := v[k]; ok {
				if arr, ok := tests.([]any); ok {
					return mapsFromAnySlice(arr), nil
				}
			}
		}
		// Single object with question-like fields.
		if _, ok := firstString(v, "question", "input", "query", "prompt"); ok {
			return []map[string]any{v}, nil
		}
		if vars, ok := v["vars"].(map[string]any); ok {
			_ = vars
			return []map[string]any{v}, nil
		}
		return nil, fmt.Errorf("unsupported promptfoo format: top-level object has no tests array")
	default:
		return nil, fmt.Errorf("unsupported promptfoo format: %T", parsed)
	}
}

// parseSimpleYAML parses a small YAML subset used by Promptfoo test files:
// mappings, sequences, quoted/unquoted scalars, ints, bools, null, nested
// indentation, and block scalars (|, >, |-, >-, |+, >+). It intentionally does
// not support anchors, tags, merge keys, or complex keys - enough for common
// --import-promptfoo files without adding a dependency.
func parseSimpleYAML(s string) (any, error) {
	raw := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	type yline struct {
		indent int
		text   string
		raw    string
	}
	var yl []yline
	for _, ln := range raw {
		trimmed := strings.TrimSpace(ln)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(ln) - len(strings.TrimLeft(ln, " "))
		yl = append(yl, yline{indent: indent, text: ln[indent:], raw: ln})
	}
	if len(yl) == 0 {
		return nil, fmt.Errorf("empty YAML")
	}
	i := 0
	parseBlockScalar := func(parentIndent int, style string) string {
		// Consume yl lines that belong to block scalar: indented more than parent,
		// or blank/comment-only lines in raw source between them. We only have
		// non-empty/non-comment yl entries, so scan raw lines using source position
		// is harder; instead consume yl entries with indent > parentIndent.
		var blockLines []string
		minIndent := -1
		for i < len(yl) && yl[i].indent > parentIndent {
			if minIndent < 0 || yl[i].indent < minIndent {
				minIndent = yl[i].indent
			}
			blockLines = append(blockLines, yl[i].raw)
			i++
		}
		if minIndent < 0 {
			minIndent = parentIndent + 2
		}
		// strip common indent
		stripped := make([]string, 0, len(blockLines))
		for _, bl := range blockLines {
			if len(bl) >= minIndent {
				stripped = append(stripped, bl[minIndent:])
			} else {
				stripped = append(stripped, strings.TrimLeft(bl, " "))
			}
		}
		folded := strings.HasPrefix(style, ">")
		chomp := "clip"
		if strings.HasSuffix(style, "-") {
			chomp = "strip"
		} else if strings.HasSuffix(style, "+") {
			chomp = "keep"
		}
		var b strings.Builder
		for idx, ln := range stripped {
			if folded {
				if ln == "" {
					b.WriteString("\n")
				} else {
					if idx > 0 && stripped[idx-1] != "" {
						b.WriteByte(' ')
					}
					b.WriteString(ln)
				}
			} else {
				b.WriteString(ln)
				b.WriteString("\n")
			}
		}
		out := b.String()
		switch chomp {
		case "strip":
			out = strings.TrimRight(out, "\n")
		case "clip":
			out = strings.TrimRight(out, "\n") + "\n"
			if folded {
				out = strings.TrimRight(out, "\n") + "\n"
			}
			// single trailing newline
			for strings.HasSuffix(out, "\n\n") {
				out = strings.TrimSuffix(out, "\n")
			}
		case "keep":
			// keep as-is
		}
		if folded && chomp != "keep" {
			out = strings.TrimRight(out, "\n")
			if chomp == "clip" {
				out += "\n"
			}
		}
		return out
	}
	var parseNode func(indent int) (any, error)
	parseNode = func(indent int) (any, error) {
		if i >= len(yl) || yl[i].indent < indent {
			return nil, nil
		}
		if strings.HasPrefix(yl[i].text, "- ") || yl[i].text == "-" {
			var arr []any
			for i < len(yl) && yl[i].indent == indent && (strings.HasPrefix(yl[i].text, "- ") || yl[i].text == "-") {
				itemText := strings.TrimSpace(strings.TrimPrefix(yl[i].text, "-"))
				itemIndent := yl[i].indent
				i++
				if itemText == "" {
					v, err := parseNode(indent + 2)
					if err != nil {
						return nil, err
					}
					arr = append(arr, v)
					continue
				}
				if k, v, ok := splitYAMLKV(itemText); ok {
					m := map[string]any{}
					if v == "" {
						nv, err := parseNode(itemIndent + 2)
						if err != nil {
							return nil, err
						}
						m[k] = nv
					} else if isBlockScalar(v) {
						m[k] = parseBlockScalar(itemIndent, v)
					} else {
						m[k] = parseYAMLScalar(v)
					}
					for i < len(yl) && yl[i].indent > itemIndent && !strings.HasPrefix(yl[i].text, "- ") {
						kk, vv, ok2 := splitYAMLKV(yl[i].text)
						if !ok2 {
							break
						}
						keyIndent := yl[i].indent
						i++
						if vv == "" {
							nv, err := parseNode(keyIndent + 2)
							if err != nil {
								return nil, err
							}
							m[kk] = nv
						} else if isBlockScalar(vv) {
							m[kk] = parseBlockScalar(keyIndent, vv)
						} else {
							m[kk] = parseYAMLScalar(vv)
						}
					}
					arr = append(arr, m)
					continue
				}
				arr = append(arr, parseYAMLScalar(itemText))
			}
			return arr, nil
		}
		m := map[string]any{}
		for i < len(yl) && yl[i].indent == indent && !strings.HasPrefix(yl[i].text, "- ") {
			k, v, ok := splitYAMLKV(yl[i].text)
			if !ok {
				return nil, fmt.Errorf("invalid YAML mapping line: %q", yl[i].text)
			}
			keyIndent := yl[i].indent
			i++
			if v == "" {
				nv, err := parseNode(indent + 2)
				if err != nil {
					return nil, err
				}
				m[k] = nv
			} else if isBlockScalar(v) {
				m[k] = parseBlockScalar(keyIndent, v)
			} else {
				m[k] = parseYAMLScalar(v)
			}
		}
		return m, nil
	}
	v, err := parseNode(yl[0].indent)
	if err != nil {
		return nil, err
	}
	return v, nil
}

func isBlockScalar(v string) bool {
	switch v {
	case "|", "|-", "|+", ">", ">-", ">+":
		return true
	default:
		return false
	}
}

func splitYAMLKV(s string) (string, string, bool) {
	idx := strings.Index(s, ":")
	if idx < 0 {
		return "", "", false
	}
	k := strings.TrimSpace(s[:idx])
	v := strings.TrimSpace(s[idx+1:])
	// handle inline comments for unquoted scalars
	if v != "" && !strings.HasPrefix(v, "\"") && !strings.HasPrefix(v, "'") && !strings.HasPrefix(v, "[") && !strings.HasPrefix(v, "{") {
		if c := strings.Index(v, " #"); c >= 0 {
			v = strings.TrimSpace(v[:c])
		}
	}
	return k, v, k != ""
}

func parseYAMLScalar(v string) any {
	v = strings.TrimSpace(v)
	if len(v) >= 2 {
		if (v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'') {
			return v[1 : len(v)-1]
		}
	}
	switch strings.ToLower(v) {
	case "null", "~":
		return nil
	case "true":
		return true
	case "false":
		return false
	}
	if i, err := strconv.ParseInt(v, 10, 64); err == nil {
		return int(i)
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		if strings.ContainsAny(v, ".eE") {
			return f
		}
	}
	// inline flow sequence [a, b]
	if strings.HasPrefix(v, "[") && strings.HasSuffix(v, "]") {
		inner := strings.TrimSpace(v[1 : len(v)-1])
		if inner == "" {
			return []any{}
		}
		parts := splitFlowItems(inner)
		arr := make([]any, 0, len(parts))
		for _, p := range parts {
			arr = append(arr, parseYAMLScalar(p))
		}
		return arr
	}
	return v
}

func splitFlowItems(s string) []string {
	var parts []string
	depth, start, inQ, q := 0, 0, byte(0), byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQ != 0 {
			if c == inQ {
				inQ = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQ = c
			_ = q
			continue
		}
		if c == '[' || c == '{' {
			depth++
			continue
		}
		if c == ']' || c == '}' {
			if depth > 0 {
				depth--
			}
			continue
		}
		if c == ',' && depth == 0 {
			parts = append(parts, strings.TrimSpace(s[start:i]))
			start = i + 1
		}
	}
	parts = append(parts, strings.TrimSpace(s[start:]))
	return parts
}

func mapsFromAnySlice(arr []any) []map[string]any {
	out := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		if v, ok := item.(map[string]any); ok {
			out = append(out, v)
		}
	}
	return out
}

func promptfooCase(tc map[string]any) (question, answer string, docIDs []string) {
	vars, _ := tc["vars"].(map[string]any)
	if vars == nil {
		vars = map[string]any{}
	}
	// Question
	if q, ok := firstString(vars, "question", "input", "query", "prompt"); ok {
		question = q
	} else if q, ok := firstString(tc, "question", "input", "query", "prompt"); ok {
		question = q
	}
	// Answer
	if a, ok := firstString(vars, "answer", "expected", "output"); ok {
		answer = a
	} else if a, ok := firstString(tc, "answer", "expected", "output"); ok {
		answer = a
	} else if a := answerFromAssert(tc["assert"]); a != "" {
		answer = a
	} else if a := answerFromAssert(vars["assert"]); a != "" {
		answer = a
	}
	// Retrieved / context / doc_ids
	docIDs = extractDocIDs(vars["context"])
	if len(docIDs) == 0 {
		docIDs = extractDocIDs(vars["retrieved"])
	}
	if len(docIDs) == 0 {
		docIDs = extractDocIDs(vars["contexts"])
	}
	if len(docIDs) == 0 {
		docIDs = extractDocIDs(tc["context"])
	}
	if len(docIDs) == 0 {
		docIDs = extractDocIDs(tc["retrieved"])
	}
	if len(docIDs) == 0 {
		docIDs = extractDocIDs(tc["doc_ids"])
	}
	return question, answer, docIDs
}

func firstString(m map[string]any, keys ...string) (string, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s), true
			}
		}
	}
	return "", false
}

func answerFromAssert(v any) string {
	arr, ok := v.([]any)
	if !ok {
		return ""
	}
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if s, ok := m["value"].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func extractDocIDs(v any) []string {
	switch x := v.(type) {
	case string:
		if strings.TrimSpace(x) == "" {
			return nil
		}
		return []string{strings.TrimSpace(x)}
	case []any:
		var out []string
		for _, item := range x {
			switch s := item.(type) {
			case string:
				if strings.TrimSpace(s) != "" {
					out = append(out, strings.TrimSpace(s))
				}
			case map[string]any:
				if t, ok := s["text"].(string); ok && strings.TrimSpace(t) != "" {
					out = append(out, strings.TrimSpace(t))
				} else if t, ok := s["content"].(string); ok && strings.TrimSpace(t) != "" {
					out = append(out, strings.TrimSpace(t))
				} else if t, ok := s["id"].(string); ok && strings.TrimSpace(t) != "" {
					out = append(out, strings.TrimSpace(t))
				}
			}
		}
		return out
	case []string:
		var out []string
		for _, s := range x {
			if strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	default:
		return nil
	}
}

func runScheduler(dsn, ollamaURL, goldenPath, goldenVersion, scoreModel, every string) {
	d, err := time.ParseDuration(every)
	if err != nil {
		log.Fatalf("bad interval %q: %v", every, err)
	}
	if d <= 0 {
		log.Fatalf("interval must be positive, got %q", every)
	}
	for {
		if err := scoreOnce(dsn, ollamaURL, goldenPath, goldenVersion, scoreModel); err != nil {
			log.Printf("scheduled eval failed: %v", err)
		}
		log.Printf("next scheduled eval in %s", d)
		time.Sleep(d)
	}
}

func float64Ptr(f float64) *float64 { return &f }

// evalTimeout bounds one suite run. 48 pairs take ~8 min on an idle 4060 but well over 30
// when the judge shares the GPU with live traffic (every request swaps models), so the
// default is generous and EVAL_TIMEOUT overrides it.
func evalTimeout() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("EVAL_TIMEOUT")); err == nil && d > 0 {
		return d
	}
	return 90 * time.Minute
}

// evalTally is the suite summary. A pair whose answer yields no scorable claim is
// not a zero: the judge was never asked anything, so it is counted as unmeasured
// and kept out of the mean (audit 2026-11-18 C4). Misses and unmeasured pairs are
// different facts and stay separate.
type evalTally struct {
	sumF, sumP, sumR                              float64
	scored, misses, refuted, noClaims, unsolvable int
}

func (t *evalTally) add(faithfulness float64, claims int, miss, unsolvable bool, precision, recall float64) {
	switch {
	case miss:
		t.misses++
	case claims == 0:
		t.noClaims++
	default:
		t.sumF += faithfulness
		t.scored++
		if faithfulness == 0 {
			t.refuted++
		}
	}
	if unsolvable {
		t.unsolvable++
	}
	t.sumP += precision
	t.sumR += recall
}

func scoreOnce(dsn, ollamaURL, goldenPath, goldenVersion, scoreModel string) error {
	ctx, cancel := context.WithTimeout(context.Background(), evalTimeout())
	defer cancel()
	// The window is this run, measured rather than inferred: the prober that
	// keeps sampling is usually the server's, in another process, which is
	// exactly why the counter is persisted.
	runStart := time.Now()
	raw, err := os.ReadFile(goldenPath)
	if err != nil {
		return err
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	// The doc ids the validator must accept come from the ingested corpus, which
	// is the same set retrieval can return. Reading them from the database rather
	// than the clean/ folder keeps a binary-only deployment scoring.
	known := map[string]bool{}
	docRows, err := conn.Query(ctx, `SELECT DISTINCT doc_id FROM chunks`)
	if err != nil {
		return fmt.Errorf("read corpus doc ids: %w", err)
	}
	for docRows.Next() {
		var id string
		if err := docRows.Scan(&id); err != nil {
			docRows.Close()
			return fmt.Errorf("read corpus doc ids: %w", err)
		}
		known[id] = true
	}
	docRows.Close()
	if err := docRows.Err(); err != nil {
		return fmt.Errorf("read corpus doc ids: %w", err)
	}
	pairs, err := evals.LoadGolden(raw, known)
	if err != nil {
		return fmt.Errorf("%s: %w (is the corpus ingested? run --ingest)", goldenPath, err)
	}
	embedModel := os.Getenv("EMBED_MODEL")
	if embedModel == "" {
		embedModel = "nomic-embed-text"
	}
	embedder := evals.NewEmbedder(ollamaURL, embedModel)
	search := func(ctx context.Context, q string, k int) ([]evals.Chunk, error) {
		return evals.Search(ctx, pgAdapter{conn}, embedder, q, k)
	}
	var judge evals.Judge
	judgeName := os.Getenv("JUDGE_MODEL")
	if judgeName == "" {
		judgeName = "qwen3:8b"
	}
	if os.Getenv("JUDGE_BACKEND") == "groq" {
		key := os.Getenv("GROQ_API_KEY")
		if key == "" {
			return errors.New("GROQ_API_KEY is empty")
		}
		model := envOr("GROQ_JUDGE_MODEL", defaultGroqModel)
		judge = evals.NewGroqJudge(model, key)
		judgeName = "groq/" + model
	} else {
		judge = evals.NewOllamaJudge(ollamaURL, judgeName)
	}
	topK := 5
	var tally evalTally
	auditLog := audit.SQLStore{Exec: pgAdapter{conn}, Query: pgAdapter{conn}}
	if err := auditLog.Append(ctx, audit.EvalStarted(goldenVersion, scoreModel, len(pairs))); err != nil {
		log.Printf("audit: %v", err)
	}
	// Track L: with --score-model the answers come from the named model (same
	// retrieval, same judge); without it the frozen golden answers are scored
	// exactly as before.
	var answer evals.Answerer
	if scoreModel != "" {
		gen := router.NewOllamaClient(ollamaURL)
		answer = func(ctx context.Context, question, contextText string) (string, int, error) {
			text, usage, err := gen.GenerateWith(ctx, scoreModel,
				[]router.Message{{Role: "user", Content: "Answer the question using only the context below. Reply in one or two full sentences.\n\nContext:\n" + contextText + "\n\nQuestion: " + question}},
				router.GenParams{MaxTokens: 256, Temperature: float64Ptr(0)})
			if err != nil {
				return "", 0, err
			}
			return text, usage.CompletionTokens, nil
		}
	}
	run, err := evals.StartOrResumeRun(ctx, pgAdapter{conn}, goldenVersion, judgeName, scoreModel, evals.JudgePromptVersion, runStart, len(pairs))
	if err != nil {
		return fmt.Errorf("start run: %w", err)
	}
	done := make(map[string]bool, len(run.Pairs))
	for _, p := range run.Pairs {
		done[p.Question] = true
		// Fold what an earlier attempt already judged into this run's summary, so the
		// number at the end covers the whole suite rather than only the tail.
		tally.add(p.Faithfulness, p.Claims, p.RetrievalMiss, p.Unsolvable(), p.Precision, p.Recall)
	}
	if run.Resumed {
		log.Printf("resuming run %d: %d/%d pairs already judged (each pair is stored as it lands; a crash no longer loses the run)", run.ID, len(run.Pairs), len(pairs))
	}
	for i, p := range pairs {
		if done[p.Question] {
			continue
		}
		var res evals.PairResult
		var err error
		if answer != nil {
			res, err = evals.ScoreGeneratedPair(ctx, p, search, judge, answer, topK)
		} else {
			res, err = evals.ScorePair(ctx, p, search, judge, topK)
		}
		if err != nil {
			// Mark the run failed but keep every pair already judged: the next attempt
			// resumes from here instead of re-judging the whole suite.
			if ferr := evals.FailRun(ctx, pgAdapter{conn}, run.ID); ferr != nil {
				log.Printf("could not mark run %d failed: %v", run.ID, ferr)
			}
			return fmt.Errorf("pair %d (run %d kept %d/%d pairs): %w", i+1, run.ID, len(done), len(pairs), err)
		}
		if err := evals.AddPair(ctx, pgAdapter{conn}, run.ID, res); err != nil {
			if ferr := evals.FailRun(ctx, pgAdapter{conn}, run.ID); ferr != nil {
				log.Printf("could not mark run %d failed: %v", run.ID, ferr)
			}
			return fmt.Errorf("store pair %d (run %d): %w", i+1, run.ID, err)
		}
		done[res.Question] = true
		tally.add(res.Faithfulness, len(res.Claims), res.RetrievalMiss, evals.Unsolvable(res), res.Precision, res.Recall)
		log.Printf("pair %d miss=%v faith=%.2f p=%.2f r=%.2f trimmed=%d q=%.60q", i+1, res.RetrievalMiss, res.Faithfulness, res.Precision, res.Recall, res.Trimmed, res.Question)
	}
	n := float64(len(pairs))
	avgF := 0.0
	if tally.scored > 0 {
		avgF = tally.sumF / float64(tally.scored) // faith where retrieved; misses and unmeasured pairs excluded
	} else {
		// Nothing was judged, so there is no faithfulness measurement. The run is still
		// recorded (its miss rows are evidence about retrieval), but drift and the gate
		// ignore it - a 0.000 here would read as "everything was hallucinated" when the
		// truth is "nothing was asked of the judge".
		log.Printf("warning: no judged pairs - all %d were retrieval misses; is the corpus ingested? run --ingest. This run is evidence about retrieval, not a faithfulness score", tally.misses)
	}
	// unsolvable = misses + fully refuted: the share of the suite no router could have
	// rescued, which is the ceiling any routing policy is measured against. It is printed
	// next to the score so a low faith number is never read as a routing opportunity.
	log.Printf("suite n=%d scored=%d misses=%d refuted=%d no-claims=%d unsolvable=%d judge=%s prompt=%s faith=%.3f precision=%.3f recall=%.3f",
		len(pairs), tally.scored, tally.misses, tally.refuted, tally.noClaims, tally.unsolvable, judgeName, evals.JudgePromptVersion, avgF, tally.sumP/n, tally.sumR/n)
	if err := evals.FinishRun(ctx, pgAdapter{conn}, run.ID, avgF); err != nil {
		return fmt.Errorf("finish run %d: %w", run.ID, err)
	}
	runID := run.ID
	threshold := evalThreshold()
	rep, err := evals.DriftReportFor(ctx, pgAdapter{conn}, goldenVersion, threshold)
	if err != nil {
		return fmt.Errorf("drift report: %w", err)
	}
	if err := auditLog.Append(ctx, audit.EvalFinished(runID, avgF, rep.Alert)); err != nil {
		log.Printf("audit: %v", err)
	}
	log.Printf("eval_run id=%d golden=%s faith=%.3f threshold=%.2f alert=%v runs=%d delta=%.3f misses_now=%d",
		runID, goldenVersion, avgF, threshold, rep.Alert, rep.Runs, rep.Delta, rep.MissesNow)
	logRunGPU(ctx, conn, runStart, time.Now())
	return nil
}

// logRunGPU prints what the card did during this run. It never fails the run:
// the measurement is evidence about comparability, not a gate. No samples means
// the prober was off, and that is said plainly instead of being read as a quiet
// GPU (a zero here would be a claim nobody measured).
func logRunGPU(ctx context.Context, db pgDB, from, to time.Time) {
	sum, err := gpu.SQLStore{Query: gpuAdapter{pgAdapter{db}}}.Summary(ctx, from, to)
	if err != nil {
		log.Printf("gpu during this run: unavailable (%v)", err)
		return
	}
	if sum.Samples == 0 {
		log.Printf("gpu during this run: no samples - the prober was not running, so comparability is unknown")
		return
	}
	msg := fmt.Sprintf("gpu during this run: %d samples, mean %.0f%% util, peak %.1f of %.1f GB VRAM",
		sum.Samples, sum.UtilMean,
		float64(sum.MemPeakBytes)/(1<<30), float64(sum.MemTotalBytes)/(1<<30))
	if sum.MaxTempC > 0 {
		msg += fmt.Sprintf(", peak %.0fC", sum.MaxTempC)
	}
	msg += fmt.Sprintf(", %d model swap(s)", sum.Swaps)
	if sum.Swaps > 0 {
		msg += " - a swap unloads one model to load another, so this run is not directly comparable with a quiet one"
	}
	if sum.ThrottledSamples > 0 {
		msg += fmt.Sprintf("; thermally throttled in %d/%d samples - clocks were cut, so latency is not comparable either", sum.ThrottledSamples, sum.Samples)
	}
	log.Printf("%s", msg)
}

func runSearch(dsn, ollamaURL, query string) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close(ctx)
	embedModel := os.Getenv("EMBED_MODEL")
	if embedModel == "" {
		embedModel = "nomic-embed-text"
	}
	hits, err := evals.Search(ctx, pgAdapter{conn}, evals.NewEmbedder(ollamaURL, embedModel), query, 5)
	if err != nil {
		log.Fatal(err)
	}
	for i, h := range hits {
		snip := h.Text
		if len(snip) > 120 {
			snip = snip[:120] + "…"
		}
		log.Printf("#%d [%s] %s", i+1, h.DocID, snip)
	}
}

func runIngest(dsn, ollamaURL string) {
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close(ctx)
	chunks, err := evals.ReadClean("evals/corpus/clean")
	if err != nil {
		log.Fatal(err)
	}
	embedModel := os.Getenv("EMBED_MODEL")
	if embedModel == "" {
		embedModel = "nomic-embed-text"
	}
	// Track Q: sidecars live beside the clean corpus (never inside it, so the
	// cleaner cannot wipe them); a re-ingest embeds only changed chunks.
	cache := evals.NewHashCache("evals/corpus/cache", embedModel, evals.NewEmbedder(ollamaURL, embedModel))
	n, err := evals.Ingest(ctx, pgAdapter{conn}, chunks, cache)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("ingested %d chunks (cache hits=%d new=%d corrupt=%d model_changed=%d)",
		n, cache.Hits, cache.New, cache.Corrupt, cache.ModelChanged)
}

// isLoopbackRemote reports whether a request came from this machine. It parses
// the peer address rather than trusting a header, because a header is the thing
// a remote client controls.
func isLoopbackRemote(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// consoleGuard keeps the operator surface on the machine that runs it. The
// console returns stored prompts verbatim and can start GPU work, so a peer that
// is not loopback is refused unless the operator set CONSOLE_REMOTE=true
// deliberately. The refusal uses the same error envelope as every other gateway
// error, so a client parses one shape.
func consoleGuard(allowRemote bool, next http.Handler) http.Handler {
	token := os.Getenv("CONSOLE_TOKEN")
	if !allowRemote {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isLoopbackRemote(r.RemoteAddr) {
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
				"code":     "console_local_only",
				"message":  "the console is reachable from this machine only; set CONSOLE_REMOTE=true to allow remote clients",
				"trace_id": "",
			}})
		})
	}
	// Remote mode: require CONSOLE_TOKEN if set.
	if token != "" {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			if auth != "Bearer "+token {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
					"code":     "console_unauthorized",
					"message":  "console requires CONSOLE_TOKEN bearer token",
					"trace_id": "",
				}})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	return next
}

// securityHeaders is the console's browser contract: no framing, no MIME
// sniffing, no referrer leakage, and no script or style the binary did not ship.
// The two font hosts are the console's only third-party origins.
func securityHeaders(next http.Handler) http.Handler {
	const csp = "default-src 'self'; " +
		"style-src 'self' https://fonts.googleapis.com; " +
		"font-src https://fonts.gstatic.com; " +
		"img-src 'self' data:; " +
		"connect-src 'self'; " +
		"frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		// Every response carries the id the API reference promises. Chat and
		// gateway error handlers overwrite it with the id that names their spans;
		// console and trace reads keep this one, which identifies the request
		// even though it has no span of its own.
		if h.Get("X-Trace-ID") == "" {
			h.Set("X-Trace-ID", tracker.NewWorkflowID())
		}
		next.ServeHTTP(w, r)
	})
}

// withCrossOriginProtection rejects state-changing browser requests from another
// origin (Sec-Fetch-Site, falling back to Origin vs Host). Non-browser clients —
// curl, an SDK, an agent — send neither header and are unaffected.
func withCrossOriginProtection(next http.Handler) http.Handler {
	return http.NewCrossOriginProtection().Handler(next)
}

// purger is the one method the retention sweep needs, so the sweep is testable
// without a database.
type purger interface {
	Exec(ctx context.Context, sql string, args ...any) (int64, error)
}

// tableRetention is one table's window. table and column are constants chosen by
// the caller, never client input; the cutoff is a typed interval below.
type tableRetention struct {
	table, column string
	keep          time.Duration
}

// purgeTelemetry deletes rows older than each window. See RULES.md §7 and
// PRIVACY.md: before this sweep existed the policy was prose and three tables
// grew forever.
func purgeTelemetry(ctx context.Context, db purger, windows ...tableRetention) (map[string]int64, error) {
	out := make(map[string]int64, len(windows))
	for _, w := range windows {
		rows, err := db.Exec(ctx,
			`DELETE FROM `+w.table+` WHERE `+w.column+` < now() - make_interval(secs => $1)`,
			int64(w.keep/time.Second))
		if err != nil {
			return out, fmt.Errorf("%s: %w", w.table, err)
		}
		out[w.table] = rows
	}
	return out, nil
}

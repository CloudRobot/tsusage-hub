package main

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func setupTestServer(t *testing.T) *sql.DB {
	t.Helper()
	initServerTimezone()
	dir := t.TempDir()
	d, err := initDB(filepath.Join(dir, "usage.db"))
	if err != nil {
		t.Fatalf("initDB failed: %v", err)
	}
	db = d
	respCache = newTTLCache(0) // caching disabled by default in tests
	readAuthRequired = false
	eventsRetentionDays = 0
	authToken = ""
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func postReport(t *testing.T, payload ReportPayload) map[string]any {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/report", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	handleReport(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("handleReport status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode report response: %v (%s)", err, rec.Body.String())
	}
	return out
}

func getJSON(t *testing.T, handler http.HandlerFunc, url string, into any) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, url, nil)
	rec := httptest.NewRecorder()
	handler(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s", url, rec.Code, rec.Body.String())
	}
	if into != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
			t.Fatalf("decode %s: %v (%s)", url, err, rec.Body.String())
		}
	}
	return rec
}

func approx(t *testing.T, got, want float64, label string) {
	t.Helper()
	if diff := got - want; diff > 1e-5 || diff < -1e-5 {
		t.Errorf("%s = %v, want %v", label, got, want)
	}
}

func countRows(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("count query %q failed: %v", query, err)
	}
	return n
}

// ---------------------------------------------------------------------------
// schema / migration
// ---------------------------------------------------------------------------

func TestSchemaMigrationAddsReasoningIdempotently(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "legacy.db")

	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	if _, err := legacy.Exec(`
		CREATE TABLE usage_records (
			date TEXT NOT NULL, machine TEXT NOT NULL, client TEXT NOT NULL, model TEXT NOT NULL,
			input INTEGER NOT NULL, output INTEGER NOT NULL, cache_read INTEGER NOT NULL,
			cache_write INTEGER NOT NULL, total INTEGER NOT NULL, cost REAL NOT NULL,
			last_active_at TEXT NOT NULL DEFAULT '', updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (date, machine, client, model)
		);
		CREATE TABLE usage_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT, ts TEXT NOT NULL, date TEXT NOT NULL,
			machine TEXT NOT NULL, client TEXT NOT NULL, model TEXT NOT NULL,
			input INTEGER NOT NULL, output INTEGER NOT NULL, cache_read INTEGER NOT NULL,
			cache_write INTEGER NOT NULL, total INTEGER NOT NULL, cost REAL NOT NULL,
			total_after INTEGER NOT NULL DEFAULT 0, cost_after REAL NOT NULL DEFAULT 0
		);
		INSERT INTO usage_records (date, machine, client, model, input, output, cache_read, cache_write, total, cost)
		VALUES ('2026-05-01','m1','codex','gpt','100','50','900','0','1060','1.5');
		INSERT INTO usage_events (ts, date, machine, client, model, input, output, cache_read, cache_write, total, cost)
		VALUES ('2026-05-01 10:00:00','2026-05-01','m1','codex','gpt','100','50','900','0','1060','1.5');
	`); err != nil {
		t.Fatalf("seed legacy schema: %v", err)
	}
	legacy.Close()

	// first migration
	d1, err := initDB(path)
	if err != nil {
		t.Fatalf("initDB (1st) failed: %v", err)
	}
	var reasoning int64
	if err := d1.QueryRow(`SELECT reasoning FROM usage_records WHERE date='2026-05-01'`).Scan(&reasoning); err != nil {
		t.Fatalf("reasoning column missing on usage_records: %v", err)
	}
	if reasoning != 10 { // 1060 - (100+50+900+0)
		t.Errorf("back-filled reasoning = %d, want 10", reasoning)
	}
	var evReasoning int64
	if err := d1.QueryRow(`SELECT reasoning FROM usage_events`).Scan(&evReasoning); err != nil {
		t.Fatalf("reasoning column missing on usage_events: %v", err)
	}
	if evReasoning != 10 {
		t.Errorf("back-filled event reasoning = %d, want 10", evReasoning)
	}
	d1.Close()

	// second run must be a no-op (idempotent)
	d2, err := initDB(path)
	if err != nil {
		t.Fatalf("initDB (2nd) failed: %v", err)
	}
	defer d2.Close()
	var total int64
	if err := d2.QueryRow(`SELECT total FROM usage_records WHERE date='2026-05-01'`).Scan(&total); err != nil {
		t.Fatalf("row lost after 2nd migration: %v", err)
	}
	if total != 1060 {
		t.Errorf("total = %d, want 1060", total)
	}
	// indexes must exist
	for _, idx := range []string{
		"idx_usage_date_machine_client_model", "idx_usage_date_client",
		"idx_events_machine_ts", "idx_events_client_ts", "idx_events_date_ts",
	} {
		var name string
		if err := d2.QueryRow(`SELECT name FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&name); err != nil {
			t.Errorf("index %s missing: %v", idx, err)
		}
	}
}

func TestEnsureColumnDetectsExisting(t *testing.T) {
	setupTestServer(t)
	// already present -> must not error
	if err := ensureColumn(db, "usage_records", "reasoning", `ALTER TABLE usage_records ADD COLUMN reasoning INTEGER NOT NULL DEFAULT 0`); err != nil {
		t.Fatalf("ensureColumn on existing column failed: %v", err)
	}
}

// ---------------------------------------------------------------------------
// handleReport
// ---------------------------------------------------------------------------

func TestReportReasoningExplicitAndDerived(t *testing.T) {
	setupTestServer(t)

	// explicit reasoning
	postReport(t, ReportPayload{
		Machine: "m1", SchemaVersion: 2,
		Records: []Record{{
			Date: "2026-05-01", Client: "claude", Model: "sonnet",
			Input: 100, Output: 50, CR: 900, CW: 0, Reasoning: 7, Total: 1057, Cost: 1.0,
			LastActiveAt: "2026-05-01 10:00:00",
		}},
	})
	// no reasoning uploaded, but total > sum -> derived
	postReport(t, ReportPayload{
		Machine: "m1", SchemaVersion: 2,
		Records: []Record{{
			Date: "2026-05-01", Client: "codex", Model: "gpt",
			Input: 100, Output: 50, CR: 900, CW: 0, Total: 1060, Cost: 1.0,
			LastActiveAt: "2026-05-01 11:00:00",
		}},
	})

	var resp DailyResponse
	getJSON(t, handleDaily, "/api/daily?period=day&date=2026-05-01&by_machine=1", &resp)

	got := map[string]int64{}
	for _, it := range resp.Items {
		got[it.Client] = it.Reasoning
	}
	if got["claude"] != 7 {
		t.Errorf("explicit reasoning = %d, want 7", got["claude"])
	}
	if got["codex"] != 10 {
		t.Errorf("derived reasoning = %d, want 10", got["codex"])
	}
	if resp.Totals.Reasoning != 17 {
		t.Errorf("totals.reasoning = %d, want 17", resp.Totals.Reasoning)
	}
	// total stays closed with its components
	for _, it := range resp.Items {
		if sum := it.Input + it.Output + it.CR + it.CW + it.Reasoning; sum != it.Total {
			t.Errorf("%s: components %d != total %d", it.Client, sum, it.Total)
		}
	}
}

func TestReportZeroRecordRemovesEvents(t *testing.T) {
	setupTestServer(t)

	postReport(t, ReportPayload{
		Machine: "m1",
		Records: []Record{{
			Date: "2026-05-02", Client: "pi", Model: "gpt",
			Input: 10, Output: 5, CR: 100, Total: 115, Cost: 0.5,
			LastActiveAt: "2026-05-02 09:00:00",
		}},
	})
	if n := countRows(t, `SELECT COUNT(*) FROM usage_events WHERE client='pi'`); n != 1 {
		t.Fatalf("expected 1 event after first report, got %d", n)
	}

	// same key reported as all-zero -> record and its events must disappear
	postReport(t, ReportPayload{
		Machine: "m1",
		Records: []Record{{Date: "2026-05-02", Client: "pi", Model: "gpt"}},
	})
	if n := countRows(t, `SELECT COUNT(*) FROM usage_records WHERE client='pi'`); n != 0 {
		t.Errorf("usage_records row not deleted, count=%d", n)
	}
	if n := countRows(t, `SELECT COUNT(*) FROM usage_events WHERE client='pi'`); n != 0 {
		t.Errorf("orphan usage_events left behind, count=%d", n)
	}
}

func TestReportSanitizesAndCounts(t *testing.T) {
	setupTestServer(t)

	out := postReport(t, ReportPayload{
		Machine: "m1",
		Records: []Record{
			{Date: "not-a-date", Client: "claude", Model: "m", Input: 5, Total: 5},
			{Date: "2026-05-03", Client: "", Model: "m", Input: 5, Total: 5},
			{Date: "2026-05-03", Client: "claude", Model: "m", Input: -50, Output: -1, CR: -9, CW: -2, Total: 100, Cost: -3},
			{Date: "2026-05-03", Client: "codex", Model: "m", Input: 10, Output: 1, CR: 89, Total: 100, Cost: 0.2, LastActiveAt: "2026-05-03 08:00:00"},
		},
	})

	if int(out["received"].(float64)) != 4 {
		t.Errorf("received = %v, want 4", out["received"])
	}
	if int(out["accepted"].(float64)) != 2 {
		t.Errorf("accepted = %v, want 2", out["accepted"])
	}
	if int(out["rejected"].(float64)) != 2 {
		t.Errorf("rejected = %v, want 2", out["rejected"])
	}

	var input, cr, cw, output, total int64
	var cost float64
	if err := db.QueryRow(`SELECT input, output, cache_read, cache_write, total, cost FROM usage_records WHERE client='claude'`).
		Scan(&input, &output, &cr, &cw, &total, &cost); err != nil {
		t.Fatalf("select sanitized row: %v", err)
	}
	if input != 0 || output != 0 || cr != 0 || cw != 0 {
		t.Errorf("negatives not clamped: input=%d output=%d cr=%d cw=%d", input, output, cr, cw)
	}
	if cost != 0 {
		t.Errorf("negative cost not clamped: %v", cost)
	}
	if total != 100 {
		t.Errorf("total = %d, want 100", total)
	}
}

func TestReportRejectsOversizedBody(t *testing.T) {
	setupTestServer(t)
	t.Setenv("TSUSAGE_MAX_BODY_MB", "1")

	big := strings.Repeat("x", 2<<20) // 2MB > 1MB cap
	req := httptest.NewRequest(http.MethodPost, "/api/report", strings.NewReader(`{"machine":"m1","records":[{"date":"2026-05-01","client":"`+big+`","model":"m","total":1}]}`))
	rec := httptest.NewRecorder()
	handleReport(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

func TestEventsRetentionPrunesOldRows(t *testing.T) {
	setupTestServer(t)
	eventsRetentionDays = 7

	if _, err := db.Exec(`INSERT INTO usage_events (ts, date, machine, client, model, input, output, cache_read, cache_write, reasoning, total, cost)
		VALUES ('2020-01-01 00:00:00','2020-01-01','m1','claude','m',1,1,1,0,0,3,0.1)`); err != nil {
		t.Fatalf("seed old event: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO usage_events (ts, date, machine, client, model, input, output, cache_read, cache_write, reasoning, total, cost)
		VALUES (?,?, 'm1','claude','m',1,1,1,0,0,3,0.1)`, serverNow().Format("2006-01-02 15:04:05"), serverNow().Format("2006-01-02")); err != nil {
		t.Fatalf("seed recent event: %v", err)
	}

	pruneEventsIfNeeded(true)
	if n := countRows(t, `SELECT COUNT(*) FROM usage_events WHERE date='2020-01-01'`); n != 0 {
		t.Errorf("old events not pruned, count=%d", n)
	}
	if n := countRows(t, `SELECT COUNT(*) FROM usage_events`); n != 1 {
		t.Errorf("recent event was pruned, count=%d", n)
	}
}

// ---------------------------------------------------------------------------
// /api/agents
// ---------------------------------------------------------------------------

func seedAgentsFixture(t *testing.T) {
	t.Helper()
	// agentA: pure cache read, no cache write
	postReport(t, ReportPayload{
		Machine: "m1",
		Records: []Record{
			{Date: "2026-06-02", Client: "agentA", Model: "model-x", Input: 100, Output: 50, CR: 900, CW: 0, Total: 1050, Cost: 2.0, LastActiveAt: "2026-06-02 10:00:00"},
			{Date: "2026-06-02", Client: "agentA", Model: "model-y", Input: 0, Output: 0, CR: 0, CW: 0, Total: 0, Cost: 0},
		},
	})
	// agentB: has cache write + reasoning folded into total
	postReport(t, ReportPayload{
		Machine: "m2",
		Records: []Record{
			{Date: "2026-06-02", Client: "agentB", Model: "model-x", Input: 100, Output: 50, CR: 300, CW: 100, Total: 560, Cost: 1.0, LastActiveAt: "2026-06-02 11:00:00"},
		},
	})
	// agentC: no cache at all
	postReport(t, ReportPayload{
		Machine: "m1",
		Records: []Record{
			{Date: "2026-06-02", Client: "agentC", Model: "model-z", Input: 100, Output: 10, Total: 110, Cost: 0.5, LastActiveAt: "2026-06-02 12:00:00"},
		},
	})
	// previous day (for prev)
	postReport(t, ReportPayload{
		Machine: "m1",
		Records: []Record{
			{Date: "2026-06-01", Client: "agentA", Model: "model-x", Input: 200, Output: 50, CR: 600, CW: 0, Total: 850, Cost: 1.0, LastActiveAt: "2026-06-01 10:00:00"},
		},
	})
}

func TestAgentsCacheMetricsPerAgent(t *testing.T) {
	setupTestServer(t)
	seedAgentsFixture(t)

	var resp AgentsResponse
	getJSON(t, handleAgents, "/api/agents?period=day&date=2026-06-02", &resp)

	byClient := map[string]AgentItem{}
	for _, it := range resp.Items {
		byClient[it.Client] = it
	}
	if len(byClient) != 3 {
		t.Fatalf("expected 3 agents, got %d (%v)", len(byClient), resp.Items)
	}

	a := byClient["agentA"]
	// strict: 900 / (100 + 900 + 0)
	approx(t, a.Cache.HitRate, 0.9, "agentA.hit_rate")
	approx(t, a.Cache.HitRateLegacy, 0.9, "agentA.hit_rate_legacy")
	if a.Cache.ReuseRatio != nil {
		t.Errorf("agentA.reuse_ratio should be null when cw=0, got %v", *a.Cache.ReuseRatio)
	}
	if a.Cache.WriteReadRatio != nil {
		t.Errorf("agentA.write_read_ratio should be null when cw=0, got %v", *a.Cache.WriteReadRatio)
	}
	approx(t, a.Cache.ReadShareOfTotal, 900.0/1050.0, "agentA.read_share_of_total")
	if a.Cache.Semantics.HasCacheWrite {
		t.Error("agentA.semantics.has_cache_write should be false")
	}
	if a.Cache.Semantics.InputIncludesCache {
		t.Error("input_includes_cache must be false (tokscale normalizes input)")
	}

	b := byClient["agentB"]
	// strict: 300 / (100 + 300 + 100); legacy: 300 / (100 + 300)
	approx(t, b.Cache.HitRate, 0.6, "agentB.hit_rate")
	approx(t, b.Cache.HitRateLegacy, 0.75, "agentB.hit_rate_legacy")
	if b.Cache.ReuseRatio == nil {
		t.Fatal("agentB.reuse_ratio should be present when cw>0")
	}
	approx(t, *b.Cache.ReuseRatio, 0.75, "agentB.reuse_ratio")
	if b.Cache.WriteReadRatio == nil {
		t.Fatal("agentB.write_read_ratio should be present when cw>0 && cr>0")
	}
	approx(t, *b.Cache.WriteReadRatio, 100.0/300.0, "agentB.write_read_ratio")
	if !b.Cache.Semantics.HasCacheWrite {
		t.Error("agentB.semantics.has_cache_write should be true")
	}
	if !b.Cache.Semantics.HasReasoning {
		t.Error("agentB.semantics.has_reasoning should be true (560 - 550 derived)")
	}
	if b.Reasoning != 10 {
		t.Errorf("agentB.reasoning = %d, want 10", b.Reasoning)
	}

	c := byClient["agentC"]
	if c.Cache.HitRate != 0 || c.Cache.Read != 0 {
		t.Errorf("agentC should have zero cache metrics, got %+v", c.Cache)
	}
	if c.Cache.ReuseRatio != nil || c.Cache.WriteReadRatio != nil {
		t.Error("agentC ratios must be null")
	}

	// shares must sum to 1 and be computed from aggregated totals
	var shareTokens, shareCost float64
	for _, it := range resp.Items {
		shareTokens += it.ShareTokens
		shareCost += it.ShareCost
	}
	approx(t, shareTokens, 1.0, "sum(share_tokens)")
	approx(t, shareCost, 1.0, "sum(share_cost)")

	// per-agent model breakdown
	if len(a.ByModels) != 1 || a.ByModels[0].Model != "model-x" {
		t.Fatalf("agentA.by_models = %+v", a.ByModels)
	}
	approx(t, a.ByModels[0].ShareTokens, 1.0, "agentA model share")
	if a.Models != 1 || a.Machines != 1 {
		t.Errorf("agentA models/machines = %d/%d, want 1/1", a.Models, a.Machines)
	}

	// prev period summary
	if a.Prev == nil {
		t.Fatal("agentA.prev missing")
	}
	if a.Prev.Total != 850 {
		t.Errorf("agentA.prev.total = %d, want 850", a.Prev.Total)
	}
	approx(t, a.Prev.HitRate, 600.0/800.0, "agentA.prev.hit_rate")
	if byClient["agentB"].Prev != nil {
		t.Error("agentB should have no prev data")
	}
}

func TestAgentsFilters(t *testing.T) {
	setupTestServer(t)
	seedAgentsFixture(t)

	var byMachine AgentsResponse
	getJSON(t, handleAgents, "/api/agents?period=day&date=2026-06-02&machine=m1", &byMachine)
	if len(byMachine.Items) != 2 {
		t.Fatalf("machine filter: expected 2 agents, got %d", len(byMachine.Items))
	}
	for _, it := range byMachine.Items {
		if it.Client == "agentB" {
			t.Error("machine filter leaked agentB (m2)")
		}
	}

	var byClient AgentsResponse
	getJSON(t, handleAgents, "/api/agents?period=day&date=2026-06-02&client=agentB", &byClient)
	if len(byClient.Items) != 1 || byClient.Items[0].Client != "agentB" {
		t.Fatalf("client filter: got %+v", byClient.Items)
	}
	approx(t, byClient.Items[0].ShareTokens, 1.0, "single agent share")

	var byModel AgentsResponse
	getJSON(t, handleAgents, "/api/agents?period=day&date=2026-06-02&model=model-x", &byModel)
	if len(byModel.Items) != 2 {
		t.Fatalf("model filter: expected 2 agents, got %d", len(byModel.Items))
	}
	for _, it := range byModel.Items {
		for _, m := range it.ByModels {
			if m.Model != "model-x" {
				t.Errorf("model filter leaked model %s", m.Model)
			}
		}
	}
}

func TestComputeAgentCacheNullSemantics(t *testing.T) {
	m := computeAgentCache(0, 0, 0, 0, 0)
	if m.HitRate != 0 || m.HitRateLegacy != 0 || m.ReadShareOfTotal != 0 {
		t.Errorf("empty input should produce zeros, got %+v", m)
	}
	if m.ReuseRatio != nil || m.WriteReadRatio != nil {
		t.Error("empty input must produce null ratios")
	}

	// cw > 0 but cr == 0 -> reuse_ratio present, write_read_ratio null
	m2 := computeAgentCache(10, 0, 5, 20, 0)
	if m2.ReuseRatio == nil || *m2.ReuseRatio != 0 {
		t.Errorf("reuse_ratio = %v, want 0", m2.ReuseRatio)
	}
	if m2.WriteReadRatio != nil {
		t.Errorf("write_read_ratio should be null when cr=0, got %v", *m2.WriteReadRatio)
	}
}

// ---------------------------------------------------------------------------
// /api/daily, /api/trend, /api/heatmap, /api/machines
// ---------------------------------------------------------------------------

func TestDailyMachinesRespectsFilters(t *testing.T) {
	setupTestServer(t)
	seedAgentsFixture(t)

	// client filter must also narrow the machines breakdown (regression fix)
	var resp DailyResponse
	getJSON(t, handleDaily, "/api/daily?period=day&date=2026-06-02&by_machine=1&client=agentB", &resp)
	if len(resp.Items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(resp.Items))
	}
	if len(resp.Machines) != 1 || resp.Machines[0].Machine != "m2" {
		t.Fatalf("machines breakdown ignored client filter: %+v", resp.Machines)
	}

	var resp2 DailyResponse
	getJSON(t, handleDaily, "/api/daily?period=day&date=2026-06-02&by_machine=1&machine=m1", &resp2)
	if len(resp2.Machines) != 1 || resp2.Machines[0].Machine != "m1" {
		t.Fatalf("machines breakdown ignored machine filter: %+v", resp2.Machines)
	}
}

func TestTrendBucketsAndClientCache(t *testing.T) {
	setupTestServer(t)
	seedAgentsFixture(t)

	var resp TrendResponse
	getJSON(t, handleTrend, "/api/trend?period=day&start_date=2026-06-02&end_date=2026-06-02", &resp)
	if resp.Granularity != "day" {
		t.Fatalf("granularity = %s, want day", resp.Granularity)
	}
	if len(resp.Buckets) != 1 {
		t.Fatalf("expected 1 bucket, got %d", len(resp.Buckets))
	}
	b := resp.Buckets[0]
	if b.Key != "2026-06-02" {
		t.Errorf("bucket key = %s", b.Key)
	}
	if b.CR != 1200 || b.Input != 300 || b.CW != 100 {
		t.Errorf("bucket cache fields wrong: input=%d cr=%d cw=%d", b.Input, b.CR, b.CW)
	}
	cc, ok := b.ByClientCache["agentB"]
	if !ok {
		t.Fatal("by_client_cache missing agentB")
	}
	approx(t, cc.HitRate, 0.6, "trend by_client_cache hit_rate")
	// model-y was reported as all-zero, so it must not show up at all
	if len(b.ByModel) != 2 || b.ByModel["model-x"] != 1610 || b.ByModel["model-z"] != 110 {
		t.Errorf("by_model = %+v, want {model-x:1610, model-z:110}", b.ByModel)
	}
}

func TestTrendHourlyFromEvents(t *testing.T) {
	setupTestServer(t)
	postReport(t, ReportPayload{
		Machine: "m1",
		Records: []Record{
			{Date: "2026-06-05", Client: "claude", Model: "sonnet", Input: 100, Output: 10, CR: 900, Total: 1010, Cost: 1.0, LastActiveAt: "2026-06-05 09:30:00"},
			{Date: "2026-06-05", Client: "codex", Model: "gpt", Input: 50, Output: 5, CR: 50, CW: 10, Total: 115, Cost: 0.2, LastActiveAt: "2026-06-05 21:15:00"},
		},
	})

	var resp TrendResponse
	getJSON(t, handleTrend, "/api/trend?period=day&start_date=2026-06-05&end_date=2026-06-05&granularity=hour", &resp)
	if resp.Granularity != "hour" {
		t.Fatalf("granularity = %s, want hour", resp.Granularity)
	}
	if len(resp.Buckets) != 24 {
		t.Fatalf("expected 24 hourly buckets, got %d", len(resp.Buckets))
	}

	byKey := map[string]TrendBucket{}
	for _, b := range resp.Buckets {
		byKey[b.Key] = b
	}
	b9, ok := byKey["2026-06-05 09"]
	if !ok {
		t.Fatalf("bucket 2026-06-05 09 missing")
	}
	if b9.Total != 1010 {
		t.Errorf("09h total = %d, want 1010", b9.Total)
	}
	approx(t, b9.ByClientCache["claude"].HitRate, 0.9, "hourly claude hit_rate")
	b21 := byKey["2026-06-05 21"]
	if b21.Total != 115 {
		t.Errorf("21h total = %d, want 115", b21.Total)
	}
	approx(t, b21.ByClientCache["codex"].HitRate, 50.0/110.0, "hourly codex hit_rate")
}

func TestTrendLongRangeNotTruncated(t *testing.T) {
	setupTestServer(t)
	// 120-day range used to be silently truncated at 65 seeded buckets
	var resp TrendResponse
	getJSON(t, handleTrend, "/api/trend?period=week&start_date=2026-01-01&end_date=2026-04-30", &resp)
	if len(resp.Buckets) != 120 {
		t.Fatalf("expected 120 seeded daily buckets, got %d", len(resp.Buckets))
	}
}

func TestHeatmapFiltersZeroRowsAndGroupsByClient(t *testing.T) {
	setupTestServer(t)
	seedAgentsFixture(t)

	// zero-total row inserted directly (handleReport deletes zero records)
	if _, err := db.Exec(`INSERT INTO usage_records (date, machine, client, model, input, output, cache_read, cache_write, reasoning, total, cost)
		VALUES ('2026-06-03','m1','ghost','m',0,0,0,0,0,0,0)`); err != nil {
		t.Fatalf("seed zero row: %v", err)
	}

	var payload map[string]any
	getJSON(t, handleHeatmap, "/api/heatmap?start_date=2026-06-01&end_date=2026-06-05", &payload)
	days := payload["days"].([]any)
	for _, d := range days {
		if d.(map[string]any)["date"].(string) == "2026-06-03" {
			t.Error("heatmap returned a zero-total day (missing total > 0 filter)")
		}
	}

	var grouped map[string]any
	getJSON(t, handleHeatmap, "/api/heatmap?start_date=2026-06-02&end_date=2026-06-02&group_by=client", &grouped)
	byClient, ok := grouped["by_client"].(map[string]any)
	if !ok {
		t.Fatal("group_by=client did not return by_client")
	}
	if _, ok := byClient["agentA"]; !ok {
		t.Errorf("by_client missing agentA: %v", byClient)
	}
}

func TestMachinesPeriodAndCache(t *testing.T) {
	setupTestServer(t)
	seedAgentsFixture(t)
	respCache = newTTLCache(time.Minute)

	var all []MachineStat
	rec := getJSON(t, handleMachines, "/api/machines", &all)
	if len(all) != 2 {
		t.Fatalf("expected 2 machines, got %d", len(all))
	}
	if rec.Header().Get("X-Cache") != "MISS" {
		t.Errorf("first call should be a cache MISS, got %q", rec.Header().Get("X-Cache"))
	}
	rec2 := getJSON(t, handleMachines, "/api/machines", nil)
	if rec2.Header().Get("X-Cache") != "HIT" {
		t.Errorf("second call should be a cache HIT, got %q", rec2.Header().Get("X-Cache"))
	}

	// report write must invalidate the cache
	postReport(t, ReportPayload{Machine: "m3", Records: []Record{
		{Date: "2026-06-02", Client: "agentZ", Model: "m", Input: 1, Output: 1, Total: 2, Cost: 0.1, LastActiveAt: "2026-06-02 13:00:00"},
	}})
	rec3 := getJSON(t, handleMachines, "/api/machines", &all)
	if rec3.Header().Get("X-Cache") != "MISS" {
		t.Errorf("cache not invalidated after report, got %q", rec3.Header().Get("X-Cache"))
	}
	if len(all) != 3 {
		t.Errorf("expected 3 machines after new report, got %d", len(all))
	}

	var ranged []MachineStat
	getJSON(t, handleMachines, "/api/machines?period=day&date=2026-06-01", &ranged)
	if len(ranged) != 1 || ranged[0].Machine != "m1" {
		t.Errorf("period filter wrong: %+v", ranged)
	}
}

// ---------------------------------------------------------------------------
// middleware: gzip / ETag / read auth / version
// ---------------------------------------------------------------------------

func TestGzipAndETag(t *testing.T) {
	payload := []byte(`{"data":"` + strings.Repeat("a", 2048) + `"}`)
	h := withEncoding(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))

	// gzip
	req := httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip encoding, got %q", rec.Header().Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	got, _ := io.ReadAll(zr)
	if !bytes.Equal(got, payload) {
		t.Error("gzip round-trip mismatch")
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("ETag missing")
	}

	// conditional GET -> 304
	req2 := httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	req2.Header.Set("If-None-Match", etag)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNotModified {
		t.Errorf("status = %d, want 304", rec2.Code)
	}
	if rec2.Body.Len() != 0 {
		t.Error("304 must not carry a body")
	}

	// no Accept-Encoding -> plain body
	req3 := httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req3)
	if rec3.Header().Get("Content-Encoding") != "" {
		t.Error("unexpected gzip without Accept-Encoding")
	}
	if !bytes.Equal(rec3.Body.Bytes(), payload) {
		t.Error("plain body mismatch")
	}
}

func TestReadAuthOptional(t *testing.T) {
	setupTestServer(t)
	authToken = "secret"
	readAuthRequired = true
	t.Cleanup(func() { authToken = ""; readAuthRequired = false })

	protected := withReadAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true}`))
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/daily", nil)
	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/api/daily", nil)
	req2.Header.Set("X-Auth-Token", "secret")
	rec2 := httptest.NewRecorder()
	protected.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Errorf("authorized status = %d, want 200", rec2.Code)
	}

	// report endpoint stays on its own auth path
	req3 := httptest.NewRequest(http.MethodPost, "/api/report", strings.NewReader(`{}`))
	rec3 := httptest.NewRecorder()
	protected.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Errorf("/api/report must bypass read auth, got %d", rec3.Code)
	}
}

func TestVersionEndpoint(t *testing.T) {
	setupTestServer(t)
	var out map[string]any
	getJSON(t, handleVersion, "/api/version", &out)
	if out["version"] != serverVersion {
		t.Errorf("version = %v, want %s", out["version"], serverVersion)
	}
	caps, ok := out["capabilities"].([]any)
	if !ok || len(caps) == 0 {
		t.Fatalf("capabilities missing: %v", out["capabilities"])
	}
}

func TestDeriveReasoning(t *testing.T) {
	cases := []struct {
		in, out, cr, cw, rs, total, want int64
	}{
		{100, 50, 900, 0, 0, 1060, 10}, // derived
		{100, 50, 900, 0, 7, 1057, 7},  // explicit wins
		{100, 50, 900, 0, 0, 1050, 0},  // already closed
		{100, 50, 900, 0, 0, 900, 0},   // total below components
	}
	for _, c := range cases {
		got := deriveReasoning(c.in, c.out, c.cr, c.cw, c.rs, c.total)
		if got != c.want {
			t.Errorf("deriveReasoning(%d,%d,%d,%d,%d,%d) = %d, want %d",
				c.in, c.out, c.cr, c.cw, c.rs, c.total, got, c.want)
		}
	}
}

func TestPrevDateRange(t *testing.T) {
	initServerTimezone()
	cases := []struct {
		period, start, end, wantStart, wantEnd string
	}{
		{"day", "2026-06-02", "2026-06-02", "2026-06-01", "2026-06-01"},
		{"week", "2026-06-01", "2026-06-07", "2026-05-25", "2026-05-31"},
		{"month", "2026-03-01", "2026-03-31", "2026-02-01", "2026-02-28"},
		{"year", "2026-01-01", "2026-12-31", "2025-01-01", "2025-12-31"},
	}
	for _, c := range cases {
		gs, ge := prevDateRange(c.period, c.start, c.end)
		if gs != c.wantStart || ge != c.wantEnd {
			t.Errorf("prevDateRange(%s,%s,%s) = %s..%s, want %s..%s",
				c.period, c.start, c.end, gs, ge, c.wantStart, c.wantEnd)
		}
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed web/index.html
var indexHTML []byte

// serverVersion is reported by /api/version together with the capability list.
const serverVersion = "2.1.0"

var serverCapabilities = []string{
	"api/agents",
	"api/trend:granularity=hour",
	"api/trend:by_client_cache",
	"api/trend:by_model",
	"api/heatmap:group_by=client",
	"api/machines:period",
	"reasoning",
	"gzip",
	"etag",
	"events_retention",
	"response_cache",
}

type Record struct {
	Date         string  `json:"date"`
	Client       string  `json:"client"`
	Model        string  `json:"model"`
	Input        int64   `json:"input"`
	Output       int64   `json:"output"`
	CR           int64   `json:"cr"`
	CW           int64   `json:"cw"`
	Reasoning    int64   `json:"reasoning,omitempty"`
	Total        int64   `json:"total"`
	Cost         float64 `json:"cost"`
	LastActiveAt string  `json:"last_active_at,omitempty"`
}

type ReportRange struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

type ReportPayload struct {
	SchemaVersion int          `json:"schema_version"`
	Machine       string       `json:"machine"`
	User          string       `json:"user"`
	OS            string       `json:"os"`
	BucketTZ      string       `json:"bucket_tz"`
	SourceTZ      string       `json:"source_tz"`
	SystemTZ      string       `json:"system_tz"`
	SyncedAt      string       `json:"synced_at"`
	Timezone      string       `json:"timezone"` // kept for backward compatibility; server does no TZ conversion
	Range         *ReportRange `json:"range,omitempty"`
	ReplaceFrom   string       `json:"replace_from,omitempty"`
	Records       []Record     `json:"records"`
}

type DailyItem struct {
	Date         string  `json:"date"`
	Client       string  `json:"client"`
	Model        string  `json:"model"`
	Input        int64   `json:"input"`
	Output       int64   `json:"output"`
	CR           int64   `json:"cr"`
	CW           int64   `json:"cw"`
	Reasoning    int64   `json:"reasoning"`
	Total        int64   `json:"total"`
	Cost         float64 `json:"cost"`
	Machines     string  `json:"machines"`
	LastActiveAt string  `json:"last_active_at"`
}

type MachineStat struct {
	Machine      string  `json:"machine"`
	OS           string  `json:"os"`
	SourceTZ     string  `json:"source_tz"`
	LastSyncAt   string  `json:"last_sync_at"`
	LastActiveAt string  `json:"last_active_at"`
	LastSeen     string  `json:"last_seen"`
	Tokens       int64   `json:"tokens"`
	Cost         float64 `json:"cost"`
}

type HeatmapDay struct {
	Date  string  `json:"date"`
	Total int64   `json:"total"`
	Cost  float64 `json:"cost"`
}

// HeatmapClientDay is the per-agent daily breakdown returned by /api/heatmap?group_by=client.
type HeatmapClientDay struct {
	Date    string  `json:"date"`
	Input   int64   `json:"input"`
	CR      int64   `json:"cr"`
	CW      int64   `json:"cw"`
	Total   int64   `json:"total"`
	Cost    float64 `json:"cost"`
	HitRate float64 `json:"hit_rate"`
}

type DailyResponse struct {
	ServerToday string        `json:"server_today"`
	Timezone    string        `json:"timezone"`
	Date        string        `json:"date"`
	StartDate   string        `json:"start_date,omitempty"`
	EndDate     string        `json:"end_date,omitempty"`
	Period      string        `json:"period,omitempty"`
	Items       []DailyItem   `json:"items"`
	Machines    []MachineStat `json:"machines"`
	Totals      struct {
		Input     int64   `json:"input"`
		Output    int64   `json:"output"`
		CR        int64   `json:"cr"`
		CW        int64   `json:"cw"`
		Reasoning int64   `json:"reasoning"`
		Total     int64   `json:"total"`
		Cost      float64 `json:"cost"`
	} `json:"totals"`
}

// ClientCacheBucket carries the per-agent cache numbers of one trend bucket.
type ClientCacheBucket struct {
	Input   int64   `json:"input"`
	CR      int64   `json:"cr"`
	CW      int64   `json:"cw"`
	Total   int64   `json:"total"`
	Cost    float64 `json:"cost"`
	HitRate float64 `json:"hit_rate"`
}

type TrendBucket struct {
	Key           string                       `json:"key"`
	Total         int64                        `json:"total"`
	Cost          float64                      `json:"cost"`
	Input         int64                        `json:"input"`
	Output        int64                        `json:"output"`
	CR            int64                        `json:"cr"`
	CW            int64                        `json:"cw"`
	Reasoning     int64                        `json:"reasoning"`
	ByMachine     map[string]int64             `json:"by_machine"`
	ByClient      map[string]int64             `json:"by_client"`
	CostByMachine map[string]float64           `json:"cost_by_machine"`
	CostByClient  map[string]float64           `json:"cost_by_client"`
	ByModel       map[string]int64             `json:"by_model"`
	CostByModel   map[string]float64           `json:"cost_by_model"`
	ByClientCache map[string]ClientCacheBucket `json:"by_client_cache"`
}

type TrendResponse struct {
	ServerToday string        `json:"server_today"`
	Timezone    string        `json:"timezone"`
	Period      string        `json:"period"`
	Granularity string        `json:"granularity"`
	StartDate   string        `json:"start_date"`
	EndDate     string        `json:"end_date"`
	Buckets     []TrendBucket `json:"buckets"`
}

type RecentEvent struct {
	ID         int64   `json:"id"`
	TS         string  `json:"ts"`
	Date       string  `json:"date"`
	Machine    string  `json:"machine"`
	OS         string  `json:"os"`
	SourceTZ   string  `json:"source_tz"`
	Client     string  `json:"client"`
	Model      string  `json:"model"`
	Input      int64   `json:"input"`
	Output     int64   `json:"output"`
	CR         int64   `json:"cr"`
	CW         int64   `json:"cw"`
	Reasoning  int64   `json:"reasoning"`
	Total      int64   `json:"total"`
	Cost       float64 `json:"cost"`
	TotalAfter int64   `json:"total_after"`
	CostAfter  float64 `json:"cost_after"`
}

type RecentResponse struct {
	ServerToday string        `json:"server_today"`
	Timezone    string        `json:"timezone"`
	Mode        string        `json:"mode"` // "events" (incremental deltas) | "snapshot" (fallback)
	Items       []RecentEvent `json:"items"`
}

// AgentCacheSemantics documents how a given agent reports cache fields, so the UI can
// flag agents whose numbers are not comparable (no cache write collected, reasoning folded into total...).
type AgentCacheSemantics struct {
	InputIncludesCache bool `json:"input_includes_cache"`
	HasCacheWrite      bool `json:"has_cache_write"`
	HasReasoning       bool `json:"has_reasoning"`
}

// AgentCacheMetrics is always computed from SUM()ed aggregates of a single agent
// (never from an average of per-row ratios).
type AgentCacheMetrics struct {
	Read             int64               `json:"read"`
	Write            int64               `json:"write"`
	HitRate          float64             `json:"hit_rate"`
	HitRateLegacy    float64             `json:"hit_rate_legacy"`
	ReuseRatio       *float64            `json:"reuse_ratio"`
	WriteReadRatio   *float64            `json:"write_read_ratio"`
	ReadShareOfTotal float64             `json:"read_share_of_total"`
	Semantics        AgentCacheSemantics `json:"semantics"`
}

type AgentModelItem struct {
	Model       string            `json:"model"`
	Input       int64             `json:"input"`
	Output      int64             `json:"output"`
	CR          int64             `json:"cr"`
	CW          int64             `json:"cw"`
	Reasoning   int64             `json:"reasoning"`
	Total       int64             `json:"total"`
	Cost        float64           `json:"cost"`
	ShareTokens float64           `json:"share_tokens"`
	ShareCost   float64           `json:"share_cost"`
	Cache       AgentCacheMetrics `json:"cache"`
}

type AgentPrev struct {
	Total   int64   `json:"total"`
	Cost    float64 `json:"cost"`
	CR      int64   `json:"cr"`
	CW      int64   `json:"cw"`
	HitRate float64 `json:"hit_rate"`
}

type AgentItem struct {
	Client       string            `json:"client"`
	Input        int64             `json:"input"`
	Output       int64             `json:"output"`
	CR           int64             `json:"cr"`
	CW           int64             `json:"cw"`
	Reasoning    int64             `json:"reasoning"`
	Total        int64             `json:"total"`
	Cost         float64           `json:"cost"`
	Models       int               `json:"models"`
	Machines     int               `json:"machines"`
	LastActiveAt string            `json:"last_active_at"`
	ShareTokens  float64           `json:"share_tokens"`
	ShareCost    float64           `json:"share_cost"`
	Cache        AgentCacheMetrics `json:"cache"`
	Prev         *AgentPrev        `json:"prev,omitempty"`
	ByModels     []AgentModelItem  `json:"by_models"`
}

type AgentTotals struct {
	Input     int64             `json:"input"`
	Output    int64             `json:"output"`
	CR        int64             `json:"cr"`
	CW        int64             `json:"cw"`
	Reasoning int64             `json:"reasoning"`
	Total     int64             `json:"total"`
	Cost      float64           `json:"cost"`
	Cache     AgentCacheMetrics `json:"cache"`
}

type AgentsResponse struct {
	ServerToday string      `json:"server_today"`
	Timezone    string      `json:"timezone"`
	Period      string      `json:"period"`
	StartDate   string      `json:"start_date"`
	EndDate     string      `json:"end_date"`
	PrevStart   string      `json:"prev_start_date,omitempty"`
	PrevEnd     string      `json:"prev_end_date,omitempty"`
	Items       []AgentItem `json:"items"`
	Totals      AgentTotals `json:"totals"`
}

var (
	db        *sql.DB
	authToken string
	serverLoc *time.Location
	serverTZ  string

	readAuthRequired    bool
	eventsRetentionDays int
	respCache           *ttlCache

	pruneMu     sync.Mutex
	lastPruneAt time.Time
)

func initServerTimezone() {
	tz := strings.TrimSpace(os.Getenv("TZ"))
	if tz == "" {
		tz = "Asia/Shanghai"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		log.Printf("[warn] failed to load timezone %q (%v), falling back to UTC+8 (Asia/Shanghai)", tz, err)
		loc = time.FixedZone("Asia/Shanghai", 8*3600)
		tz = "Asia/Shanghai"
	}
	serverLoc = loc
	serverTZ = tz
	time.Local = loc
}

func serverNow() time.Time {
	if serverLoc != nil {
		return time.Now().In(serverLoc)
	}
	return time.Now()
}

func isValidISODate(s string) bool {
	if len(s) != 10 {
		return false
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func maxFloat64(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func clampNonNeg64(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func clampNonNegFloat(v float64) float64 {
	if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

func round6(v float64) float64 {
	return math.Round(v*1e6) / 1e6
}

// deriveReasoning keeps `total` closed with its components: clients that fold reasoning
// tokens into `total` without uploading the field get it back-filled here.
func deriveReasoning(input, output, cr, cw, reasoning, total int64) int64 {
	if reasoning > 0 {
		return reasoning
	}
	sum := input + output + cr + cw
	if total > sum {
		return total - sum
	}
	return 0
}

// ---------------------------------------------------------------------------
// Short TTL response cache (invalidated on every successful report write)
// ---------------------------------------------------------------------------

type cacheEntry struct {
	body    []byte
	expires time.Time
}

type ttlCache struct {
	mu    sync.RWMutex
	items map[string]cacheEntry
	ttl   time.Duration
}

func newTTLCache(ttl time.Duration) *ttlCache {
	return &ttlCache{items: make(map[string]cacheEntry), ttl: ttl}
}

func (c *ttlCache) get(key string) ([]byte, bool) {
	if c == nil || c.ttl <= 0 {
		return nil, false
	}
	c.mu.RLock()
	e, ok := c.items[key]
	c.mu.RUnlock()
	if !ok || time.Now().After(e.expires) {
		return nil, false
	}
	return e.body, true
}

func (c *ttlCache) set(key string, body []byte) {
	if c == nil || c.ttl <= 0 {
		return
	}
	c.mu.Lock()
	c.items[key] = cacheEntry{body: body, expires: time.Now().Add(c.ttl)}
	c.mu.Unlock()
}

func (c *ttlCache) invalidate() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.items = make(map[string]cacheEntry)
	c.mu.Unlock()
}

// writeJSONCached serves a JSON payload through the short TTL cache.
func writeJSONCached(w http.ResponseWriter, r *http.Request, build func() (any, error)) {
	key := r.URL.RequestURI()
	if body, ok := respCache.get(key); ok {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Cache", "HIT")
		_, _ = w.Write(body)
		return
	}
	payload, err := build()
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
		return
	}
	body, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
		return
	}
	respCache.set(key, body)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Cache", "MISS")
	_, _ = w.Write(body)
}

// ---------------------------------------------------------------------------
// Schema
// ---------------------------------------------------------------------------

func ensureColumn(d *sql.DB, table, column, alterSQL string) error {
	rows, err := d.Query(fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var cid, notnull, pk int
		var name, colType string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notnull, &dflt, &pk); err == nil && name == column {
			found = true
		}
	}
	rows.Close()
	if found {
		return nil
	}
	_, err = d.Exec(alterSQL)
	return err
}

func initDB(dbPath string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err != nil {
		return nil, fmt.Errorf("failed to create db directory: %w", err)
	}

	d, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open sqlite: %w", err)
	}

	// Pragmas for performance and concurrency on NAS
	pragmas := []string{
		"PRAGMA journal_mode = WAL;",
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA synchronous = NORMAL;",
	}
	for _, p := range pragmas {
		if _, err := d.Exec(p); err != nil {
			log.Printf("[warn] pragma %s failed: %v", p, err)
		}
	}

	schema := `
	CREATE TABLE IF NOT EXISTS usage_records (
		date TEXT NOT NULL,
		machine TEXT NOT NULL,
		client TEXT NOT NULL,
		model TEXT NOT NULL,
		input INTEGER NOT NULL,
		output INTEGER NOT NULL,
		cache_read INTEGER NOT NULL,
		cache_write INTEGER NOT NULL,
		reasoning INTEGER NOT NULL DEFAULT 0,
		total INTEGER NOT NULL,
		cost REAL NOT NULL,
		last_active_at TEXT NOT NULL DEFAULT '',
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (date, machine, client, model)
	);
	CREATE INDEX IF NOT EXISTS idx_usage_date ON usage_records(date);
	CREATE INDEX IF NOT EXISTS idx_usage_machine ON usage_records(machine);
	CREATE INDEX IF NOT EXISTS idx_usage_date_machine_client_model ON usage_records(date, machine, client, model);
	CREATE INDEX IF NOT EXISTS idx_usage_date_client ON usage_records(date, client);

	CREATE TABLE IF NOT EXISTS machines (
		machine TEXT PRIMARY KEY,
		os TEXT NOT NULL DEFAULT '',
		source_tz TEXT NOT NULL DEFAULT '',
		system_tz TEXT NOT NULL DEFAULT '',
		bucket_tz TEXT NOT NULL DEFAULT 'Asia/Shanghai',
		schema_version INTEGER NOT NULL DEFAULT 2,
		last_sync_at TEXT NOT NULL DEFAULT ''
	);

	CREATE TABLE IF NOT EXISTS usage_events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ts TEXT NOT NULL,
		date TEXT NOT NULL,
		machine TEXT NOT NULL,
		client TEXT NOT NULL,
		model TEXT NOT NULL,
		input INTEGER NOT NULL,
		output INTEGER NOT NULL,
		cache_read INTEGER NOT NULL,
		cache_write INTEGER NOT NULL,
		reasoning INTEGER NOT NULL DEFAULT 0,
		total INTEGER NOT NULL,
		cost REAL NOT NULL,
		total_after INTEGER NOT NULL DEFAULT 0,
		cost_after REAL NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_events_ts ON usage_events(ts DESC, id DESC);
	CREATE INDEX IF NOT EXISTS idx_events_date ON usage_events(date);
	CREATE INDEX IF NOT EXISTS idx_events_machine ON usage_events(machine);
	CREATE INDEX IF NOT EXISTS idx_events_machine_ts ON usage_events(machine, ts DESC);
	CREATE INDEX IF NOT EXISTS idx_events_client_ts ON usage_events(client, ts DESC);
	CREATE INDEX IF NOT EXISTS idx_events_date_ts ON usage_events(date, ts DESC);
	`
	if _, err := d.Exec(schema); err != nil {
		return nil, fmt.Errorf("failed to create schema: %w", err)
	}

	// Safe column migration for pre-v2 databases that lack usage_records.last_active_at
	hasLastActive := false
	if cols, err := d.Query(`PRAGMA table_info(usage_records)`); err == nil {
		for cols.Next() {
			var cid, notnull, pk int
			var name, colType string
			var dflt sql.NullString
			if err := cols.Scan(&cid, &name, &colType, &notnull, &dflt, &pk); err == nil && name == "last_active_at" {
				hasLastActive = true
			}
		}
		cols.Close()
	}
	if !hasLastActive {
		if _, err := d.Exec(`ALTER TABLE usage_records ADD COLUMN last_active_at TEXT NOT NULL DEFAULT ''`); err != nil {
			log.Printf("[warn] failed to add last_active_at column: %v", err)
		} else {
			_, _ = d.Exec(`UPDATE usage_records SET last_active_at = COALESCE(updated_at, '') WHERE last_active_at = ''`)
		}
	}

	// Idempotent reasoning migration (v2.1): clients fold reasoning tokens into `total`.
	for _, tbl := range []string{"usage_records", "usage_events"} {
		if err := ensureColumn(d, tbl, "reasoning",
			fmt.Sprintf(`ALTER TABLE %s ADD COLUMN reasoning INTEGER NOT NULL DEFAULT 0`, tbl)); err != nil {
			log.Printf("[warn] failed to add reasoning column on %s: %v", tbl, err)
		}
	}
	// Back-fill historical rows so total == input + output + cache_read + cache_write + reasoning.
	for _, tbl := range []string{"usage_records", "usage_events"} {
		if _, err := d.Exec(fmt.Sprintf(`
			UPDATE %s SET reasoning = total - (input + output + cache_read + cache_write)
			WHERE reasoning = 0 AND total > (input + output + cache_read + cache_write)
		`, tbl)); err != nil {
			log.Printf("[warn] failed to back-fill reasoning on %s: %v", tbl, err)
		}
	}

	return d, nil
}

func checkAuth(r *http.Request) bool {
	if authToken == "" {
		return true
	}
	token := r.Header.Get("X-Auth-Token")
	if token == "" {
		auth := r.Header.Get("Authorization")
		if strings.HasPrefix(auth, "Bearer ") {
			token = strings.TrimPrefix(auth, "Bearer ")
		}
	}
	return token == authToken
}

type recordKey struct {
	date   string
	client string
	model  string
}

type existingRecord struct {
	input        int64
	output       int64
	cr           int64
	cw           int64
	reasoning    int64
	total        int64
	cost         float64
	lastActiveAt string
}

// pruneEventsIfNeeded drops usage_events older than the retention window (throttled to once per hour).
func pruneEventsIfNeeded(force bool) {
	if eventsRetentionDays <= 0 || db == nil {
		return
	}
	pruneMu.Lock()
	if !force && !lastPruneAt.IsZero() && time.Since(lastPruneAt) < time.Hour {
		pruneMu.Unlock()
		return
	}
	lastPruneAt = time.Now()
	pruneMu.Unlock()

	cutoff := serverNow().AddDate(0, 0, -eventsRetentionDays).Format("2006-01-02")
	if res, err := db.Exec(`DELETE FROM usage_events WHERE date < ?`, cutoff); err != nil {
		log.Printf("[warn] failed to prune usage_events: %v", err)
	} else if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("[tsusage-hub] pruned %d usage_events rows older than %s", n, cutoff)
	}
}

// handleReport stores client-normalized UTC+8 records directly (no server-side timezone conversion)
// and appends positive consumption deltas to usage_events for the Recent Calls feed.
func handleReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !checkAuth(r) {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}

	// Hard cap on the request body (default 32MB, override with TSUSAGE_MAX_BODY_MB).
	maxBodyMB := 32
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv("TSUSAGE_MAX_BODY_MB"))); err == nil && v > 0 {
		maxBodyMB = v
	}
	r.Body = http.MaxBytesReader(w, r.Body, int64(maxBodyMB)<<20)

	var payload ReportPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"invalid json: %v"}`, err), http.StatusBadRequest)
		return
	}

	machine := strings.TrimSpace(payload.Machine)
	if machine == "" {
		machine = "unknown"
	}

	now := serverNow()
	serverToday := now.Format("2006-01-02")
	nowStr := now.Format("2006-01-02 15:04:05")

	syncedAt := strings.TrimSpace(payload.SyncedAt)
	if syncedAt == "" {
		syncedAt = nowStr
	}
	bucketTZ := strings.TrimSpace(payload.BucketTZ)
	if bucketTZ == "" {
		bucketTZ = serverTZ
	}
	sourceTZ := strings.TrimSpace(payload.SourceTZ)
	if sourceTZ == "" {
		sourceTZ = strings.TrimSpace(payload.Timezone)
	}
	systemTZ := strings.TrimSpace(payload.SystemTZ)
	if systemTZ == "" {
		systemTZ = sourceTZ
	}
	schemaVer := payload.SchemaVersion
	if schemaVer <= 0 {
		schemaVer = 1
	}
	if bucketTZ != "Asia/Shanghai" && bucketTZ != serverTZ {
		log.Printf("[warn] machine %s reported bucket_tz=%q (server expects UTC+8 buckets)", machine, bucketTZ)
	}

	replaceFrom := strings.TrimSpace(payload.ReplaceFrom)
	rangeEnd := ""
	if payload.Range != nil {
		rangeEnd = strings.TrimSpace(payload.Range.End)
	}
	doReplaceWindow := isValidISODate(replaceFrom) && isValidISODate(rangeEnd) && replaceFrom <= rangeEnd

	// Determine min/max dates involved so we can preload existing rows in one query
	minDate, maxDate := "", ""
	updateBounds := func(d string) {
		if !isValidISODate(d) {
			return
		}
		if minDate == "" || d < minDate {
			minDate = d
		}
		if maxDate == "" || d > maxDate {
			maxDate = d
		}
	}
	if doReplaceWindow {
		updateBounds(replaceFrom)
		updateBounds(rangeEnd)
	}

	received := len(payload.Records)
	accepted := 0
	rejected := 0

	// Sanitize: drop invalid rows, clamp negatives, back-fill reasoning.
	sanitized := make([]Record, 0, len(payload.Records))
	incomingNonZero := make(map[recordKey]bool, len(payload.Records))
	for _, rec := range payload.Records {
		rec.Client = strings.TrimSpace(rec.Client)
		rec.Model = strings.TrimSpace(rec.Model)
		if !isValidISODate(rec.Date) || rec.Client == "" || rec.Model == "" {
			rejected++
			continue
		}
		rec.Input = clampNonNeg64(rec.Input)
		rec.Output = clampNonNeg64(rec.Output)
		rec.CR = clampNonNeg64(rec.CR)
		rec.CW = clampNonNeg64(rec.CW)
		rec.Reasoning = clampNonNeg64(rec.Reasoning)
		rec.Total = clampNonNeg64(rec.Total)
		rec.Cost = clampNonNegFloat(rec.Cost)
		rec.Reasoning = deriveReasoning(rec.Input, rec.Output, rec.CR, rec.CW, rec.Reasoning, rec.Total)

		updateBounds(rec.Date)
		if rec.Total > 0 || rec.Input > 0 || rec.Output > 0 || rec.CR > 0 || rec.CW > 0 || rec.Reasoning > 0 {
			incomingNonZero[recordKey{date: rec.Date, client: rec.Client, model: rec.Model}] = true
		}
		sanitized = append(sanitized, rec)
		accepted++
	}

	tx, err := db.Begin()
	if err != nil {
		http.Error(w, `{"error":"failed to begin transaction"}`, http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	// 1. Upsert machine metadata
	if _, err := tx.Exec(`
		INSERT INTO machines (machine, os, source_tz, system_tz, bucket_tz, schema_version, last_sync_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(machine) DO UPDATE SET
			os = COALESCE(NULLIF(excluded.os, ''), machines.os),
			source_tz = COALESCE(NULLIF(excluded.source_tz, ''), machines.source_tz),
			system_tz = COALESCE(NULLIF(excluded.system_tz, ''), machines.system_tz),
			bucket_tz = COALESCE(NULLIF(excluded.bucket_tz, ''), machines.bucket_tz),
			schema_version = excluded.schema_version,
			last_sync_at = excluded.last_sync_at
	`, machine, strings.TrimSpace(payload.OS), sourceTZ, systemTZ, bucketTZ, schemaVer, syncedAt); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"failed to upsert machine: %v"}`, err), http.StatusInternalServerError)
		return
	}

	// 2. Load existing rows for this machine across affected dates
	existing := make(map[recordKey]existingRecord)
	if minDate != "" && maxDate != "" {
		eRows, err := tx.Query(`
			SELECT date, client, model, input, output, cache_read, cache_write, reasoning, total, cost,
			       COALESCE(NULLIF(last_active_at, ''), COALESCE(updated_at, ''))
			FROM usage_records
			WHERE machine = ? AND date >= ? AND date <= ?
		`, machine, minDate, maxDate)
		if err != nil {
			http.Error(w, fmt.Sprintf(`{"error":"failed to query existing records: %v"}`, err), http.StatusInternalServerError)
			return
		}
		for eRows.Next() {
			var k recordKey
			var v existingRecord
			if err := eRows.Scan(&k.date, &k.client, &k.model, &v.input, &v.output, &v.cr, &v.cw, &v.reasoning, &v.total, &v.cost, &v.lastActiveAt); err == nil {
				existing[k] = v
			}
		}
		eRows.Close()
	}

	deleteStmt, err := tx.Prepare(`
		DELETE FROM usage_records WHERE date = ? AND machine = ? AND client = ? AND model = ?
	`)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"failed to prepare delete statement: %v"}`, err), http.StatusInternalServerError)
		return
	}
	defer deleteStmt.Close()

	// Events of a removed record must go too, otherwise usage_events keeps orphan deltas.
	deleteEventsStmt, err := tx.Prepare(`
		DELETE FROM usage_events WHERE date = ? AND machine = ? AND client = ? AND model = ?
	`)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"failed to prepare event delete statement: %v"}`, err), http.StatusInternalServerError)
		return
	}
	defer deleteEventsStmt.Close()

	dropRecord := func(k recordKey) error {
		if _, err := deleteStmt.Exec(k.date, machine, k.client, k.model); err != nil {
			return err
		}
		if _, err := deleteEventsStmt.Exec(k.date, machine, k.client, k.model); err != nil {
			return err
		}
		return nil
	}

	// 3. Remove stale rows inside [replace_from, range.end] that are no longer present
	if doReplaceWindow {
		for k := range existing {
			if k.date >= replaceFrom && k.date <= rangeEnd && !incomingNonZero[k] {
				if err := dropRecord(k); err != nil {
					http.Error(w, fmt.Sprintf(`{"error":"failed to delete stale record: %v"}`, err), http.StatusInternalServerError)
					return
				}
				delete(existing, k)
			}
		}
	}

	upsertStmt, err := tx.Prepare(`
		INSERT INTO usage_records (date, machine, client, model, input, output, cache_read, cache_write, reasoning, total, cost, last_active_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(date, machine, client, model) DO UPDATE SET
			input = excluded.input,
			output = excluded.output,
			cache_read = excluded.cache_read,
			cache_write = excluded.cache_write,
			reasoning = excluded.reasoning,
			total = excluded.total,
			cost = excluded.cost,
			last_active_at = CASE
				WHEN excluded.last_active_at != '' AND (usage_records.last_active_at = '' OR excluded.last_active_at > usage_records.last_active_at)
				THEN excluded.last_active_at
				ELSE usage_records.last_active_at
			END,
			updated_at = excluded.updated_at
	`)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"failed to prepare upsert statement: %v"}`, err), http.StatusInternalServerError)
		return
	}
	defer upsertStmt.Close()

	insertEventStmt, err := tx.Prepare(`
		INSERT INTO usage_events (ts, date, machine, client, model, input, output, cache_read, cache_write, reasoning, total, cost, total_after, cost_after)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"failed to prepare event statement: %v"}`, err), http.StatusInternalServerError)
		return
	}
	defer insertEventStmt.Close()

	eventsRecorded := 0
	for _, rec := range sanitized {
		k := recordKey{date: rec.Date, client: rec.Client, model: rec.Model}

		if rec.Total == 0 && rec.Input == 0 && rec.Output == 0 && rec.CR == 0 && rec.CW == 0 && rec.Reasoning == 0 {
			if _, exists := existing[k]; exists {
				if err := dropRecord(k); err != nil {
					http.Error(w, fmt.Sprintf(`{"error":"failed to delete zero record: %v"}`, err), http.StatusInternalServerError)
					return
				}
				delete(existing, k)
			}
			continue
		}

		prev := existing[k]
		dInput := rec.Input - prev.input
		dOutput := rec.Output - prev.output
		dCR := rec.CR - prev.cr
		dCW := rec.CW - prev.cw
		dReasoning := rec.Reasoning - prev.reasoning
		dTotal := rec.Total - prev.total
		dCost := rec.Cost - prev.cost

		recActive := strings.TrimSpace(rec.LastActiveAt)
		hasNewUsage := dTotal > 0 || dCost > 0.000001

		lastActive := prev.lastActiveAt
		if recActive != "" && recActive > lastActive {
			lastActive = recActive
		}
		if hasNewUsage {
			eventTS := recActive
			if eventTS == "" {
				if rec.Date == serverToday {
					eventTS = nowStr
				} else {
					eventTS = rec.Date + " 23:59:59"
				}
			}
			if eventTS > lastActive {
				lastActive = eventTS
			}
			if _, err := insertEventStmt.Exec(
				eventTS, rec.Date, machine, rec.Client, rec.Model,
				maxInt64(0, dInput), maxInt64(0, dOutput), maxInt64(0, dCR), maxInt64(0, dCW),
				maxInt64(0, dReasoning),
				maxInt64(0, dTotal), maxFloat64(0, dCost),
				rec.Total, rec.Cost,
			); err != nil {
				http.Error(w, fmt.Sprintf(`{"error":"failed to insert event: %v"}`, err), http.StatusInternalServerError)
				return
			}
			eventsRecorded++
		} else if lastActive == "" {
			if rec.Date == serverToday {
				lastActive = nowStr
			} else {
				lastActive = rec.Date + " 23:59:59"
			}
		}

		if _, err := upsertStmt.Exec(
			rec.Date, machine, rec.Client, rec.Model,
			rec.Input, rec.Output, rec.CR, rec.CW, rec.Reasoning, rec.Total, rec.Cost,
			lastActive, nowStr,
		); err != nil {
			http.Error(w, fmt.Sprintf(`{"error":"failed to upsert usage record: %v"}`, err), http.StatusInternalServerError)
			return
		}

		existing[k] = existingRecord{
			input:        rec.Input,
			output:       rec.Output,
			cr:           rec.CR,
			cw:           rec.CW,
			reasoning:    rec.Reasoning,
			total:        rec.Total,
			cost:         rec.Cost,
			lastActiveAt: lastActive,
		}
	}

	if err := tx.Commit(); err != nil {
		http.Error(w, `{"error":"failed to commit"}`, http.StatusInternalServerError)
		return
	}

	// Aggregates changed: drop the short TTL cache and opportunistically prune old events.
	respCache.invalidate()
	pruneEventsIfNeeded(false)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success":         true,
		"received":        received,
		"accepted":        accepted,
		"rejected":        rejected,
		"count":           accepted, // kept for backward compatibility
		"events_recorded": eventsRecorded,
		"machine":         machine,
		"server_today":    serverToday,
		"timezone":        serverTZ,
	})
}

func parseDateRange(period, dateStr, startDateStr, endDateStr string) (startDate, endDate string) {
	if isValidISODate(startDateStr) && isValidISODate(endDateStr) {
		return startDateStr, endDateStr
	}

	baseDate := serverNow()
	if dateStr != "" {
		if t, err := time.ParseInLocation("2006-01-02", dateStr, serverLoc); err == nil {
			baseDate = t
		} else if t, err := time.ParseInLocation("2006-01", dateStr, serverLoc); err == nil {
			baseDate = t
		} else if t, err := time.ParseInLocation("2006", dateStr, serverLoc); err == nil {
			baseDate = t
		}
	}

	switch strings.ToLower(period) {
	case "week":
		weekday := int(baseDate.Weekday())
		if weekday == 0 {
			weekday = 7
		}
		monday := baseDate.AddDate(0, 0, -(weekday - 1))
		sunday := monday.AddDate(0, 0, 6)
		return monday.Format("2006-01-02"), sunday.Format("2006-01-02")
	case "month":
		firstDay := time.Date(baseDate.Year(), baseDate.Month(), 1, 0, 0, 0, 0, serverLoc)
		lastDay := firstDay.AddDate(0, 1, -1)
		return firstDay.Format("2006-01-02"), lastDay.Format("2006-01-02")
	case "year":
		firstDay := time.Date(baseDate.Year(), 1, 1, 0, 0, 0, 0, serverLoc)
		lastDay := time.Date(baseDate.Year(), 12, 31, 0, 0, 0, 0, serverLoc)
		return firstDay.Format("2006-01-02"), lastDay.Format("2006-01-02")
	default:
		d := baseDate.Format("2006-01-02")
		return d, d
	}
}

// prevDateRange mirrors the dashboard's "previous period" logic (day/week/month/year).
func prevDateRange(period, startDate, endDate string) (string, string) {
	ts, err1 := time.ParseInLocation("2006-01-02", startDate, serverLoc)
	te, err2 := time.ParseInLocation("2006-01-02", endDate, serverLoc)
	if err1 != nil || err2 != nil {
		return "", ""
	}
	switch strings.ToLower(period) {
	case "month":
		first := time.Date(ts.Year(), ts.Month(), 1, 0, 0, 0, 0, serverLoc)
		prevFirst := first.AddDate(0, -1, 0)
		prevLast := prevFirst.AddDate(0, 1, -1)
		return prevFirst.Format("2006-01-02"), prevLast.Format("2006-01-02")
	case "year":
		prevFirst := time.Date(ts.Year()-1, 1, 1, 0, 0, 0, 0, serverLoc)
		prevLast := time.Date(ts.Year()-1, 12, 31, 0, 0, 0, 0, serverLoc)
		return prevFirst.Format("2006-01-02"), prevLast.Format("2006-01-02")
	}
	days := int(te.Sub(ts).Hours()/24) + 1
	if days < 1 {
		days = 1
	}
	return ts.AddDate(0, 0, -days).Format("2006-01-02"), te.AddDate(0, 0, -days).Format("2006-01-02")
}

func handleDaily(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	q := r.URL.Query()
	period := q.Get("period")
	if period == "" {
		period = "day"
	}
	dateParam := q.Get("date")
	startDateParam := q.Get("start_date")
	endDateParam := q.Get("end_date")
	machineFilter := strings.TrimSpace(q.Get("machine"))
	clientFilter := strings.TrimSpace(q.Get("client"))

	serverToday := serverNow().Format("2006-01-02")
	startDate, endDate := parseDateRange(period, dateParam, startDateParam, endDateParam)
	displayDate := dateParam
	if displayDate == "" {
		displayDate = startDate
	}

	resp := DailyResponse{
		ServerToday: serverToday,
		Timezone:    serverTZ,
		Date:        displayDate,
		StartDate:   startDate,
		EndDate:     endDate,
		Period:      period,
		Items:       make([]DailyItem, 0),
		Machines:    make([]MachineStat, 0),
	}

	// 1. Query model-level records for this date/range (supports ?by_machine=1 for machine x client x model cube)
	byMachine := q.Get("by_machine") == "1" || q.Get("by_machine") == "true"
	where := "WHERE date >= ? AND date <= ? AND total > 0"
	args := []any{startDate, endDate}
	if machineFilter != "" {
		where += " AND machine = ?"
		args = append(args, machineFilter)
	}
	if clientFilter != "" {
		where += " AND client = ?"
		args = append(args, clientFilter)
	}

	var query string
	if byMachine {
		query = fmt.Sprintf(`
			SELECT client, model,
			       SUM(input) AS input,
			       SUM(output) AS output,
			       SUM(cache_read) AS cr,
			       SUM(cache_write) AS cw,
			       SUM(reasoning) AS reasoning,
			       SUM(total) AS total,
			       SUM(cost) AS cost,
			       machine AS machines,
			       MAX(COALESCE(NULLIF(last_active_at, ''), COALESCE(updated_at, ''))) AS last_active_at
			FROM usage_records
			%s
			GROUP BY machine, client, model
			ORDER BY cost DESC, total DESC
		`, where)
	} else {
		query = fmt.Sprintf(`
			SELECT client, model,
			       SUM(input) AS input,
			       SUM(output) AS output,
			       SUM(cache_read) AS cr,
			       SUM(cache_write) AS cw,
			       SUM(reasoning) AS reasoning,
			       SUM(total) AS total,
			       SUM(cost) AS cost,
			       GROUP_CONCAT(DISTINCT machine) AS machines,
			       MAX(COALESCE(NULLIF(last_active_at, ''), COALESCE(updated_at, ''))) AS last_active_at
			FROM usage_records
			%s
			GROUP BY client, model
			ORDER BY cost DESC, total DESC
		`, where)
	}

	rows, err := db.Query(query, args...)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"query failed: %v"}`, err), http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	for rows.Next() {
		var item DailyItem
		if err := rows.Scan(
			&item.Client, &item.Model,
			&item.Input, &item.Output, &item.CR, &item.CW, &item.Reasoning,
			&item.Total, &item.Cost, &item.Machines, &item.LastActiveAt,
		); err != nil {
			continue
		}
		if startDate == endDate {
			item.Date = startDate
		} else {
			item.Date = fmt.Sprintf("%s ~ %s", startDate, endDate)
		}
		resp.Items = append(resp.Items, item)
		resp.Totals.Input += item.Input
		resp.Totals.Output += item.Output
		resp.Totals.CR += item.CR
		resp.Totals.CW += item.CW
		resp.Totals.Reasoning += item.Reasoning
		resp.Totals.Total += item.Total
		resp.Totals.Cost += item.Cost
	}

	// 2. Query per-machine breakdown for this period (joined with machines metadata).
	//    The machine/client filters must be applied here too, otherwise the breakdown
	//    contradicts the items above whenever a filter is active.
	mWhere := "WHERE u.date >= ? AND u.date <= ? AND u.total > 0"
	mArgs := []any{startDate, endDate}
	if machineFilter != "" {
		mWhere += " AND u.machine = ?"
		mArgs = append(mArgs, machineFilter)
	}
	if clientFilter != "" {
		mWhere += " AND u.client = ?"
		mArgs = append(mArgs, clientFilter)
	}
	mRows, err := db.Query(fmt.Sprintf(`
		SELECT u.machine,
		       COALESCE(m.os, '') AS os,
		       COALESCE(m.source_tz, '') AS source_tz,
		       COALESCE(m.last_sync_at, '') AS last_sync_at,
		       MAX(COALESCE(NULLIF(u.last_active_at, ''), COALESCE(u.updated_at, ''))) AS last_active_at,
		       MAX(COALESCE(u.updated_at, '')) AS last_seen,
		       SUM(u.total) AS tokens,
		       SUM(u.cost) AS cost
		FROM usage_records u
		LEFT JOIN machines m ON m.machine = u.machine
		%s
		GROUP BY u.machine
		ORDER BY cost DESC, tokens DESC
	`, mWhere), mArgs...)
	if err == nil {
		defer mRows.Close()
		for mRows.Next() {
			var m MachineStat
			if err := mRows.Scan(&m.Machine, &m.OS, &m.SourceTZ, &m.LastSyncAt, &m.LastActiveAt, &m.LastSeen, &m.Tokens, &m.Cost); err == nil {
				if m.LastSyncAt != "" {
					m.LastSeen = m.LastSyncAt
				}
				resp.Machines = append(resp.Machines, m)
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// ---------------------------------------------------------------------------
// /api/agents — per-agent usage & cache efficiency (GROUP BY client first)
// ---------------------------------------------------------------------------

func computeAgentCache(input, cr, cw, total, reasoning int64) AgentCacheMetrics {
	m := AgentCacheMetrics{Read: cr, Write: cw}
	if strictDen := input + cr + cw; strictDen > 0 {
		m.HitRate = round6(float64(cr) / float64(strictDen))
	}
	if legacyDen := input + cr; legacyDen > 0 {
		m.HitRateLegacy = round6(float64(cr) / float64(legacyDen))
	}
	if cw > 0 {
		rr := round6(float64(cr) / float64(cr+cw))
		m.ReuseRatio = &rr
		if cr > 0 {
			wr := round6(float64(cw) / float64(cr))
			m.WriteReadRatio = &wr
		}
	}
	if total > 0 {
		m.ReadShareOfTotal = round6(float64(cr) / float64(total))
	}
	m.Semantics = AgentCacheSemantics{
		// The client pipeline (tokscale) normalizes `input` to exclude cache_read.
		InputIncludesCache: false,
		HasCacheWrite:      cw > 0,
		HasReasoning:       reasoning > 0,
	}
	return m
}

type agentAgg struct {
	client       string
	input        int64
	output       int64
	cr           int64
	cw           int64
	reasoning    int64
	total        int64
	cost         float64
	models       int
	machines     int
	lastActiveAt string
}

func queryAgentAgg(startDate, endDate, machineFilter, clientFilter, modelFilter string) ([]agentAgg, error) {
	where := "WHERE date >= ? AND date <= ? AND total > 0"
	args := []any{startDate, endDate}
	if machineFilter != "" {
		where += " AND machine = ?"
		args = append(args, machineFilter)
	}
	if clientFilter != "" {
		where += " AND client = ?"
		args = append(args, clientFilter)
	}
	if modelFilter != "" {
		where += " AND model = ?"
		args = append(args, modelFilter)
	}

	rows, err := db.Query(fmt.Sprintf(`
		SELECT client,
		       SUM(input), SUM(output), SUM(cache_read), SUM(cache_write), SUM(reasoning),
		       SUM(total), SUM(cost),
		       COUNT(DISTINCT model), COUNT(DISTINCT machine),
		       MAX(COALESCE(NULLIF(last_active_at, ''), COALESCE(updated_at, '')))
		FROM usage_records
		%s
		GROUP BY client
		ORDER BY cost DESC, total DESC
	`, where), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]agentAgg, 0)
	for rows.Next() {
		var a agentAgg
		if err := rows.Scan(&a.client, &a.input, &a.output, &a.cr, &a.cw, &a.reasoning,
			&a.total, &a.cost, &a.models, &a.machines, &a.lastActiveAt); err != nil {
			continue
		}
		out = append(out, a)
	}
	return out, nil
}

func queryAgentModels(startDate, endDate, machineFilter, clientFilter, modelFilter string) (map[string][]AgentModelItem, error) {
	where := "WHERE date >= ? AND date <= ? AND total > 0"
	args := []any{startDate, endDate}
	if machineFilter != "" {
		where += " AND machine = ?"
		args = append(args, machineFilter)
	}
	if clientFilter != "" {
		where += " AND client = ?"
		args = append(args, clientFilter)
	}
	if modelFilter != "" {
		where += " AND model = ?"
		args = append(args, modelFilter)
	}

	rows, err := db.Query(fmt.Sprintf(`
		SELECT client, model,
		       SUM(input), SUM(output), SUM(cache_read), SUM(cache_write), SUM(reasoning),
		       SUM(total), SUM(cost)
		FROM usage_records
		%s
		GROUP BY client, model
		ORDER BY cost DESC, total DESC
	`, where), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string][]AgentModelItem)
	for rows.Next() {
		var client string
		var m AgentModelItem
		if err := rows.Scan(&client, &m.Model, &m.Input, &m.Output, &m.CR, &m.CW, &m.Reasoning, &m.Total, &m.Cost); err != nil {
			continue
		}
		m.Cache = computeAgentCache(m.Input, m.CR, m.CW, m.Total, m.Reasoning)
		out[client] = append(out[client], m)
	}
	return out, nil
}

func handleAgents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	q := r.URL.Query()
	period := q.Get("period")
	if period == "" {
		period = "day"
	}
	startDate, endDate := parseDateRange(period, q.Get("date"), q.Get("start_date"), q.Get("end_date"))
	machineFilter := strings.TrimSpace(q.Get("machine"))
	clientFilter := strings.TrimSpace(q.Get("client"))
	modelFilter := strings.TrimSpace(q.Get("model"))

	writeJSONCached(w, r, func() (any, error) {
		aggs, err := queryAgentAgg(startDate, endDate, machineFilter, clientFilter, modelFilter)
		if err != nil {
			return nil, fmt.Errorf("agents query failed: %v", err)
		}
		modelsByClient, err := queryAgentModels(startDate, endDate, machineFilter, clientFilter, modelFilter)
		if err != nil {
			return nil, fmt.Errorf("agent models query failed: %v", err)
		}

		prevStart, prevEnd := prevDateRange(period, startDate, endDate)
		prevByClient := make(map[string]agentAgg)
		if prevStart != "" && prevEnd != "" {
			if prevAggs, err := queryAgentAgg(prevStart, prevEnd, machineFilter, clientFilter, modelFilter); err == nil {
				for _, a := range prevAggs {
					prevByClient[a.client] = a
				}
			}
		}

		var totals AgentTotals
		for _, a := range aggs {
			totals.Input += a.input
			totals.Output += a.output
			totals.CR += a.cr
			totals.CW += a.cw
			totals.Reasoning += a.reasoning
			totals.Total += a.total
			totals.Cost += a.cost
		}
		totals.Cache = computeAgentCache(totals.Input, totals.CR, totals.CW, totals.Total, totals.Reasoning)

		items := make([]AgentItem, 0, len(aggs))
		for _, a := range aggs {
			item := AgentItem{
				Client:       a.client,
				Input:        a.input,
				Output:       a.output,
				CR:           a.cr,
				CW:           a.cw,
				Reasoning:    a.reasoning,
				Total:        a.total,
				Cost:         a.cost,
				Models:       a.models,
				Machines:     a.machines,
				LastActiveAt: a.lastActiveAt,
				Cache:        computeAgentCache(a.input, a.cr, a.cw, a.total, a.reasoning),
			}
			if totals.Total > 0 {
				item.ShareTokens = round6(float64(a.total) / float64(totals.Total))
			}
			if totals.Cost > 0 {
				item.ShareCost = round6(a.cost / totals.Cost)
			}
			if p, ok := prevByClient[a.client]; ok {
				item.Prev = &AgentPrev{
					Total:   p.total,
					Cost:    p.cost,
					CR:      p.cr,
					CW:      p.cw,
					HitRate: computeAgentCache(p.input, p.cr, p.cw, p.total, p.reasoning).HitRate,
				}
			}
			models := modelsByClient[a.client]
			if models == nil {
				models = []AgentModelItem{}
			}
			for i := range models {
				if a.total > 0 {
					models[i].ShareTokens = round6(float64(models[i].Total) / float64(a.total))
				}
				if a.cost > 0 {
					models[i].ShareCost = round6(models[i].Cost / a.cost)
				}
			}
			item.ByModels = models
			items = append(items, item)
		}

		return AgentsResponse{
			ServerToday: serverNow().Format("2006-01-02"),
			Timezone:    serverTZ,
			Period:      period,
			StartDate:   startDate,
			EndDate:     endDate,
			PrevStart:   prevStart,
			PrevEnd:     prevEnd,
			Items:       items,
			Totals:      totals,
		}, nil
	})
}

// /api/trend: hourly (granularity=hour, from usage_events) or daily/monthly buckets
// broken down by machine, client and model, including per-agent cache numbers.
func handleTrend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	q := r.URL.Query()
	period := q.Get("period")
	if period == "" {
		period = "week"
	}
	startDate, endDate := parseDateRange(period, q.Get("date"), q.Get("start_date"), q.Get("end_date"))
	machineFilter := strings.TrimSpace(q.Get("machine"))
	clientFilter := strings.TrimSpace(q.Get("client"))
	modelFilter := strings.TrimSpace(q.Get("model"))

	granularity := strings.ToLower(strings.TrimSpace(q.Get("granularity")))
	if granularity != "hour" {
		granularity = "day"
		if strings.ToLower(period) == "year" {
			granularity = "month"
		}
	}

	table := "usage_records"
	dateCol := "date"
	keyExpr := "date"
	if granularity == "hour" {
		table = "usage_events"
		dateCol = "date"
		keyExpr = "substr(ts, 1, 13)"
	} else if granularity == "month" {
		keyExpr = "substr(date, 1, 7)"
	}

	bucketMap := make(map[string]*TrendBucket)
	ensureBucket := func(key string) *TrendBucket {
		b, ok := bucketMap[key]
		if !ok {
			b = &TrendBucket{
				Key:           key,
				ByMachine:     make(map[string]int64),
				ByClient:      make(map[string]int64),
				CostByMachine: make(map[string]float64),
				CostByClient:  make(map[string]float64),
				ByModel:       make(map[string]int64),
				CostByModel:   make(map[string]float64),
				ByClientCache: make(map[string]ClientCacheBucket),
			}
			bucketMap[key] = b
		}
		return b
	}

	// Pre-seed continuous X-axis labels (65-day hard cap relaxed to 1200 days / 24*62 hours).
	if granularity == "month" && len(startDate) >= 4 {
		y := startDate[:4]
		for m := 1; m <= 12; m++ {
			ensureBucket(fmt.Sprintf("%s-%02d", y, m))
		}
	} else if tStart, err1 := time.ParseInLocation("2006-01-02", startDate, serverLoc); err1 == nil {
		if tEnd, err2 := time.ParseInLocation("2006-01-02", endDate, serverLoc); err2 == nil {
			if granularity == "hour" {
				for cur, count := tStart, 0; !cur.After(tEnd) && count < 62; cur, count = cur.AddDate(0, 0, 1), count+1 {
					for h := 0; h < 24; h++ {
						ensureBucket(fmt.Sprintf("%s %02d", cur.Format("2006-01-02"), h))
					}
				}
			} else {
				for cur, count := tStart, 0; !cur.After(tEnd) && count < 1200; cur, count = cur.AddDate(0, 0, 1), count+1 {
					ensureBucket(cur.Format("2006-01-02"))
				}
			}
		}
	}

	where := fmt.Sprintf("WHERE %s >= ? AND %s <= ? AND total > 0", dateCol, dateCol)
	args := []any{startDate, endDate}
	if machineFilter != "" {
		where += " AND machine = ?"
		args = append(args, machineFilter)
	}
	if clientFilter != "" {
		where += " AND client = ?"
		args = append(args, clientFilter)
	}
	if modelFilter != "" {
		where += " AND model = ?"
		args = append(args, modelFilter)
	}

	query := fmt.Sprintf(`
		SELECT %s AS bkey, machine, client, model,
		       SUM(input), SUM(output), SUM(cache_read), SUM(cache_write), SUM(reasoning),
		       SUM(total) AS total, SUM(cost) AS cost
		FROM %s
		%s
		GROUP BY bkey, machine, client, model
		ORDER BY bkey
	`, keyExpr, table, where)

	rows, err := db.Query(query, args...)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"trend query failed: %v"}`, err), http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	for rows.Next() {
		var key, machine, client, model string
		var input, output, cr, cw, reasoning, total int64
		var cost float64
		if err := rows.Scan(&key, &machine, &client, &model,
			&input, &output, &cr, &cw, &reasoning, &total, &cost); err != nil {
			continue
		}
		b := ensureBucket(key)
		b.Total += total
		b.Cost += cost
		b.Input += input
		b.Output += output
		b.CR += cr
		b.CW += cw
		b.Reasoning += reasoning
		b.ByMachine[machine] += total
		b.ByClient[client] += total
		b.CostByMachine[machine] += cost
		b.CostByClient[client] += cost
		b.ByModel[model] += total
		b.CostByModel[model] += cost

		cc := b.ByClientCache[client]
		cc.Input += input
		cc.CR += cr
		cc.CW += cw
		cc.Total += total
		cc.Cost += cost
		if den := cc.Input + cc.CR + cc.CW; den > 0 {
			cc.HitRate = round6(float64(cc.CR) / float64(den))
		}
		b.ByClientCache[client] = cc
	}

	keys := make([]string, 0, len(bucketMap))
	for k := range bucketMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	buckets := make([]TrendBucket, 0, len(keys))
	for _, k := range keys {
		buckets = append(buckets, *bucketMap[k])
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(TrendResponse{
		ServerToday: serverNow().Format("2006-01-02"),
		Timezone:    serverTZ,
		Period:      period,
		Granularity: granularity,
		StartDate:   startDate,
		EndDate:     endDate,
		Buckets:     buckets,
	})
}

// /api/recent: latest incremental calls (from usage_events, falling back to usage_records on freshly upgraded DBs)
func handleRecent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	q := r.URL.Query()
	limit := 50
	if l, err := strconv.Atoi(q.Get("limit")); err == nil && l > 0 && l <= 200 {
		limit = l
	}
	machineFilter := strings.TrimSpace(q.Get("machine"))
	clientFilter := strings.TrimSpace(q.Get("client"))
	startDate := strings.TrimSpace(q.Get("start_date"))
	endDate := strings.TrimSpace(q.Get("end_date"))

	buildWhere := func(prefix string) (string, []any) {
		conds := []string{"1=1"}
		args := []any{}
		if machineFilter != "" {
			conds = append(conds, prefix+"machine = ?")
			args = append(args, machineFilter)
		}
		if clientFilter != "" {
			conds = append(conds, prefix+"client = ?")
			args = append(args, clientFilter)
		}
		if isValidISODate(startDate) {
			conds = append(conds, prefix+"date >= ?")
			args = append(args, startDate)
		}
		if isValidISODate(endDate) {
			conds = append(conds, prefix+"date <= ?")
			args = append(args, endDate)
		}
		return "WHERE " + strings.Join(conds, " AND "), args
	}

	where, args := buildWhere("e.")
	args = append(args, limit)
	rows, err := db.Query(fmt.Sprintf(`
		SELECT e.id, e.ts, e.date, e.machine, COALESCE(m.os, ''), COALESCE(m.source_tz, ''),
		       e.client, e.model, e.input, e.output, e.cache_read, e.cache_write, e.reasoning,
		       e.total, e.cost, e.total_after, e.cost_after
		FROM usage_events e
		LEFT JOIN machines m ON m.machine = e.machine
		%s
		ORDER BY e.ts DESC, e.id DESC
		LIMIT ?
	`, where), args...)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"recent query failed: %v"}`, err), http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	items := make([]RecentEvent, 0)
	for rows.Next() {
		var ev RecentEvent
		if err := rows.Scan(
			&ev.ID, &ev.TS, &ev.Date, &ev.Machine, &ev.OS, &ev.SourceTZ,
			&ev.Client, &ev.Model, &ev.Input, &ev.Output, &ev.CR, &ev.CW, &ev.Reasoning,
			&ev.Total, &ev.Cost, &ev.TotalAfter, &ev.CostAfter,
		); err == nil {
			items = append(items, ev)
		}
	}

	mode := "events"
	if len(items) == 0 && q.Get("events_only") != "1" {
		// Fallback on freshly upgraded DBs before the first incremental sync arrives
		mode = "snapshot"
		uWhere, uArgs := buildWhere("u.")
		uWhere += " AND u.total > 0"
		uArgs = append(uArgs, limit)
		uRows, err := db.Query(fmt.Sprintf(`
			SELECT COALESCE(NULLIF(u.last_active_at, ''), COALESCE(u.updated_at, u.date || ' 23:59:59')) AS ts,
			       u.date, u.machine, COALESCE(m.os, ''), COALESCE(m.source_tz, ''),
			       u.client, u.model, u.input, u.output, u.cache_read, u.cache_write, u.reasoning, u.total, u.cost
			FROM usage_records u
			LEFT JOIN machines m ON m.machine = u.machine
			%s
			ORDER BY ts DESC, u.cost DESC
			LIMIT ?
		`, uWhere), uArgs...)
		if err == nil {
			defer uRows.Close()
			var idx int64 = 1
			for uRows.Next() {
				var ev RecentEvent
				if err := uRows.Scan(
					&ev.TS, &ev.Date, &ev.Machine, &ev.OS, &ev.SourceTZ,
					&ev.Client, &ev.Model, &ev.Input, &ev.Output, &ev.CR, &ev.CW, &ev.Reasoning, &ev.Total, &ev.Cost,
				); err == nil {
					ev.ID = idx
					ev.TotalAfter = ev.Total
					ev.CostAfter = ev.Cost
					items = append(items, ev)
					idx++
				}
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(RecentResponse{
		ServerToday: serverNow().Format("2006-01-02"),
		Timezone:    serverTZ,
		Mode:        mode,
		Items:       items,
	})
}

// /api/heatmap: per-day totals for the contribution heatmap (default last 372 days).
// Optional ?group_by=client adds a per-agent daily breakdown with cache numbers.
func handleHeatmap(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	q := r.URL.Query()
	days := 372
	if d, err := strconv.Atoi(q.Get("days")); err == nil && d > 0 && d <= 1096 {
		days = d
	}

	now := serverNow()
	serverToday := now.Format("2006-01-02")
	endDate := serverToday
	startDate := now.AddDate(0, 0, -(days - 1)).Format("2006-01-02")
	if s := q.Get("start_date"); isValidISODate(s) {
		startDate = s
	}
	if e := q.Get("end_date"); isValidISODate(e) {
		endDate = e
	}

	where := "WHERE date >= ? AND date <= ? AND total > 0"
	args := []any{startDate, endDate}
	if m := strings.TrimSpace(q.Get("machine")); m != "" {
		where += " AND machine = ?"
		args = append(args, m)
	}
	if c := strings.TrimSpace(q.Get("client")); c != "" {
		where += " AND client = ?"
		args = append(args, c)
	}

	rows, err := db.Query(fmt.Sprintf(`
		SELECT date, SUM(total) AS total, SUM(cost) AS cost
		FROM usage_records
		%s
		GROUP BY date
		ORDER BY date
	`, where), args...)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"query failed: %v"}`, err), http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	list := make([]HeatmapDay, 0)
	for rows.Next() {
		var d HeatmapDay
		if err := rows.Scan(&d.Date, &d.Total, &d.Cost); err == nil {
			list = append(list, d)
		}
	}

	payload := map[string]any{
		"server_today": serverToday,
		"timezone":     serverTZ,
		"start_date":   startDate,
		"end_date":     endDate,
		"days":         list,
	}

	if strings.EqualFold(strings.TrimSpace(q.Get("group_by")), "client") {
		byClient := make(map[string][]HeatmapClientDay)
		cRows, err := db.Query(fmt.Sprintf(`
			SELECT date, client, SUM(input), SUM(cache_read), SUM(cache_write), SUM(total), SUM(cost)
			FROM usage_records
			%s
			GROUP BY date, client
			ORDER BY date
		`, where), args...)
		if err == nil {
			defer cRows.Close()
			for cRows.Next() {
				var d HeatmapClientDay
				var client string
				if err := cRows.Scan(&d.Date, &client, &d.Input, &d.CR, &d.CW, &d.Total, &d.Cost); err != nil {
					continue
				}
				if den := d.Input + d.CR + d.CW; den > 0 {
					d.HitRate = round6(float64(d.CR) / float64(den))
				}
				byClient[client] = append(byClient[client], d)
			}
			payload["by_client"] = byClient
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

// /api/machines: machine health list. Optional period/date/start_date/end_date narrow the
// token/cost sums; served through the short TTL cache.
func handleMachines(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	q := r.URL.Query()
	period := q.Get("period")
	startDate, endDate := "", ""
	if strings.TrimSpace(q.Get("start_date")) != "" || strings.TrimSpace(q.Get("end_date")) != "" ||
		strings.TrimSpace(q.Get("date")) != "" || strings.TrimSpace(period) != "" {
		startDate, endDate = parseDateRange(period, q.Get("date"), q.Get("start_date"), q.Get("end_date"))
	}

	writeJSONCached(w, r, func() (any, error) {
		where := "WHERE u.total > 0"
		args := []any{}
		if startDate != "" && endDate != "" {
			where += " AND u.date >= ? AND u.date <= ?"
			args = append(args, startDate, endDate)
		}

		rows, err := db.Query(fmt.Sprintf(`
			SELECT u.machine,
			       COALESCE(m.os, '') AS os,
			       COALESCE(m.source_tz, '') AS source_tz,
			       COALESCE(m.last_sync_at, '') AS last_sync_at,
			       MAX(COALESCE(NULLIF(u.last_active_at, ''), COALESCE(u.updated_at, ''))) AS last_active_at,
			       MAX(COALESCE(u.updated_at, '')) AS last_seen,
			       SUM(u.total) AS tokens,
			       SUM(u.cost) AS cost
			FROM usage_records u
			LEFT JOIN machines m ON m.machine = u.machine
			%s
			GROUP BY u.machine
			ORDER BY last_active_at DESC
		`, where), args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()

		list := make([]MachineStat, 0)
		for rows.Next() {
			var m MachineStat
			if err := rows.Scan(&m.Machine, &m.OS, &m.SourceTZ, &m.LastSyncAt, &m.LastActiveAt, &m.LastSeen, &m.Tokens, &m.Cost); err == nil {
				if m.LastSyncAt != "" {
					m.LastSeen = m.LastSyncAt
				}
				list = append(list, m)
			}
		}
		return list, nil
	})
}

func handleVersion(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"version":               serverVersion,
		"capabilities":          serverCapabilities,
		"timezone":              serverTZ,
		"server_today":          serverNow().Format("2006-01-02"),
		"read_auth":             readAuthRequired,
		"events_retention_days": eventsRetentionDays,
		"cache_ttl_ms":          int(respCache.ttl / time.Millisecond),
	})
}

func handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(indexHTML)
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"ok"}`))
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Auth-Token, Authorization")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// withReadAuth optionally protects the read APIs (TSUSAGE_READ_AUTH=1).
// Default stays open so existing dashboards keep working without a token.
func withReadAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if readAuthRequired && !strings.HasPrefix(r.URL.Path, "/api/report") && r.URL.Path != "/healthz" {
			if !checkAuth(r) {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// bufferedWriter captures the response so the middleware can add ETag / gzip.
type bufferedWriter struct {
	header http.Header
	status int
	buf    bytes.Buffer
}

func (b *bufferedWriter) Header() http.Header { return b.header }

func (b *bufferedWriter) WriteHeader(code int) {
	if b.status == 0 {
		b.status = code
	}
}

func (b *bufferedWriter) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	return b.buf.Write(p)
}

func acceptsGzip(r *http.Request) bool {
	return strings.Contains(strings.ToLower(r.Header.Get("Accept-Encoding")), "gzip")
}

func compressibleContentType(ct string) bool {
	ct = strings.ToLower(ct)
	return ct == "" ||
		strings.Contains(ct, "json") ||
		strings.Contains(ct, "html") ||
		strings.Contains(ct, "text/") ||
		strings.Contains(ct, "javascript")
}

// withEncoding buffers the response, then applies conditional GET (ETag) and gzip.
func withEncoding(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bw := &bufferedWriter{header: make(http.Header)}
		next.ServeHTTP(bw, r)
		if bw.status == 0 {
			bw.status = http.StatusOK
		}

		h := w.Header()
		for k, vs := range bw.header {
			for _, v := range vs {
				h.Add(k, v)
			}
		}

		body := bw.buf.Bytes()
		readMethod := r.Method == http.MethodGet || r.Method == http.MethodHead

		if readMethod && bw.status == http.StatusOK && len(body) > 0 {
			sum := sha1.Sum(body)
			etag := `"` + hex.EncodeToString(sum[:]) + `"`
			h.Set("ETag", etag)
			if h.Get("Cache-Control") == "" {
				h.Set("Cache-Control", "no-cache")
			}
			h.Add("Vary", "Accept-Encoding")
			if inm := r.Header.Get("If-None-Match"); inm != "" && strings.Contains(inm, etag) {
				h.Del("Content-Type")
				h.Del("Content-Length")
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}

		if bw.status == http.StatusOK && len(body) > 512 && acceptsGzip(r) &&
			compressibleContentType(h.Get("Content-Type")) {
			var gz bytes.Buffer
			zw := gzip.NewWriter(&gz)
			if _, err := zw.Write(body); err == nil && zw.Close() == nil {
				h.Set("Content-Encoding", "gzip")
				h.Add("Vary", "Accept-Encoding")
				body = gz.Bytes()
			}
		}

		w.WriteHeader(bw.status)
		if r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
	})
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name))); err == nil {
		return v
	}
	return def
}

func main() {
	initServerTimezone()

	port := os.Getenv("PORT")
	if port == "" {
		port = "3888"
	}
	dbPath := os.Getenv("DB_PATH")
	if dbPath == "" {
		dbPath = "/data/usage.db"
	}
	authToken = os.Getenv("AUTH_TOKEN")
	readAuthRequired = strings.TrimSpace(os.Getenv("TSUSAGE_READ_AUTH")) == "1"
	eventsRetentionDays = envInt("TSUSAGE_EVENTS_RETENTION_DAYS", 90)
	if eventsRetentionDays < 0 {
		eventsRetentionDays = 0
	}
	cacheTTL := time.Duration(envInt("TSUSAGE_CACHE_TTL_MS", 5000)) * time.Millisecond
	respCache = newTTLCache(cacheTTL)

	var err error
	db, err = initDB(dbPath)
	if err != nil {
		log.Fatalf("Database initialization failed: %v", err)
	}
	defer db.Close()

	pruneEventsIfNeeded(true)

	mux := http.NewServeMux()
	mux.HandleFunc("/", handleIndex)
	mux.HandleFunc("/healthz", handleHealth)
	mux.HandleFunc("/api/version", handleVersion)
	mux.HandleFunc("/api/report", handleReport)
	mux.HandleFunc("/api/daily", handleDaily)
	mux.HandleFunc("/api/agents", handleAgents)
	mux.HandleFunc("/api/trend", handleTrend)
	mux.HandleFunc("/api/recent", handleRecent)
	mux.HandleFunc("/api/heatmap", handleHeatmap)
	mux.HandleFunc("/api/machines", handleMachines)

	server := &http.Server{
		Addr:         "0.0.0.0:" + port,
		Handler:      withEncoding(withCORS(withReadAuth(mux))),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Minute,
	}

	go func() {
		log.Printf("[tsusage-hub] server listening on http://0.0.0.0:%s (db: %s, tz: %s, v%s)", port, dbPath, serverTZ, serverVersion)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server failed: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Println("[tsusage-hub] shutting down...")
}

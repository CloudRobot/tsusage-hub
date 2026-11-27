package main

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed web/index.html
var indexHTML []byte

type Record struct {
	Date         string  `json:"date"`
	Client       string  `json:"client"`
	Model        string  `json:"model"`
	Input        int64   `json:"input"`
	Output       int64   `json:"output"`
	CR           int64   `json:"cr"`
	CW           int64   `json:"cw"`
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
		Input  int64   `json:"input"`
		Output int64   `json:"output"`
		CR     int64   `json:"cr"`
		CW     int64   `json:"cw"`
		Total  int64   `json:"total"`
		Cost   float64 `json:"cost"`
	} `json:"totals"`
}

type TrendBucket struct {
	Key           string             `json:"key"`
	Total         int64              `json:"total"`
	Cost          float64            `json:"cost"`
	ByMachine     map[string]int64   `json:"by_machine"`
	ByClient      map[string]int64   `json:"by_client"`
	CostByMachine map[string]float64 `json:"cost_by_machine"`
	CostByClient  map[string]float64 `json:"cost_by_client"`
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

var (
	db        *sql.DB
	authToken string
	serverLoc *time.Location
	serverTZ  string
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
		total INTEGER NOT NULL,
		cost REAL NOT NULL,
		last_active_at TEXT NOT NULL DEFAULT '',
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (date, machine, client, model)
	);
	CREATE INDEX IF NOT EXISTS idx_usage_date ON usage_records(date);
	CREATE INDEX IF NOT EXISTS idx_usage_machine ON usage_records(machine);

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
		total INTEGER NOT NULL,
		cost REAL NOT NULL,
		total_after INTEGER NOT NULL DEFAULT 0,
		cost_after REAL NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_events_ts ON usage_events(ts DESC, id DESC);
	CREATE INDEX IF NOT EXISTS idx_events_date ON usage_events(date);
	CREATE INDEX IF NOT EXISTS idx_events_machine ON usage_events(machine);
	`
	if _, err := d.Exec(schema); err != nil {
		return nil, fmt.Errorf("failed to create schema: %w", err)
	}

	// Safe column migration for pre-v2 databases that lack usage_records.last_active_at
	hasLastActive := false
	if cols, err := d.Query(`PRAGMA table_info(usage_records)`); err == nil {
		defer cols.Close()
		for cols.Next() {
			var cid, notnull, pk int
			var name, colType string
			var dflt sql.NullString
			if err := cols.Scan(&cid, &name, &colType, &notnull, &dflt, &pk); err == nil && name == "last_active_at" {
				hasLastActive = true
			}
		}
	}
	if !hasLastActive {
		if _, err := d.Exec(`ALTER TABLE usage_records ADD COLUMN last_active_at TEXT NOT NULL DEFAULT ''`); err != nil {
			log.Printf("[warn] failed to add last_active_at column: %v", err)
		} else {
			_, _ = d.Exec(`UPDATE usage_records SET last_active_at = COALESCE(updated_at, '') WHERE last_active_at = ''`)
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
	total        int64
	cost         float64
	lastActiveAt string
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
	incomingNonZero := make(map[recordKey]bool, len(payload.Records))
	for _, rec := range payload.Records {
		if !isValidISODate(rec.Date) || rec.Client == "" || rec.Model == "" {
			continue
		}
		updateBounds(rec.Date)
		if rec.Total > 0 || rec.Input > 0 || rec.Output > 0 || rec.CR > 0 || rec.CW > 0 {
			incomingNonZero[recordKey{date: rec.Date, client: rec.Client, model: rec.Model}] = true
		}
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
			SELECT date, client, model, input, output, cache_read, cache_write, total, cost,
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
			if err := eRows.Scan(&k.date, &k.client, &k.model, &v.input, &v.output, &v.cr, &v.cw, &v.total, &v.cost, &v.lastActiveAt); err == nil {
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

	// 3. Remove stale rows inside [replace_from, range.end] that are no longer present
	if doReplaceWindow {
		for k := range existing {
			if k.date >= replaceFrom && k.date <= rangeEnd && !incomingNonZero[k] {
				if _, err := deleteStmt.Exec(k.date, machine, k.client, k.model); err != nil {
					http.Error(w, fmt.Sprintf(`{"error":"failed to delete stale record: %v"}`, err), http.StatusInternalServerError)
					return
				}
				delete(existing, k)
			}
		}
	}

	upsertStmt, err := tx.Prepare(`
		INSERT INTO usage_records (date, machine, client, model, input, output, cache_read, cache_write, total, cost, last_active_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(date, machine, client, model) DO UPDATE SET
			input = excluded.input,
			output = excluded.output,
			cache_read = excluded.cache_read,
			cache_write = excluded.cache_write,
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
		INSERT INTO usage_events (ts, date, machine, client, model, input, output, cache_read, cache_write, total, cost, total_after, cost_after)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"failed to prepare event statement: %v"}`, err), http.StatusInternalServerError)
		return
	}
	defer insertEventStmt.Close()

	eventsRecorded := 0
	for _, rec := range payload.Records {
		if !isValidISODate(rec.Date) || rec.Client == "" || rec.Model == "" {
			continue
		}
		k := recordKey{date: rec.Date, client: rec.Client, model: rec.Model}

		if rec.Total == 0 && rec.Input == 0 && rec.Output == 0 && rec.CR == 0 && rec.CW == 0 {
			if _, exists := existing[k]; exists {
				if _, err := deleteStmt.Exec(rec.Date, machine, rec.Client, rec.Model); err != nil {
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
			rec.Input, rec.Output, rec.CR, rec.CW, rec.Total, rec.Cost,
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
			total:        rec.Total,
			cost:         rec.Cost,
			lastActiveAt: lastActive,
		}
	}

	if err := tx.Commit(); err != nil {
		http.Error(w, `{"error":"failed to commit"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success":         true,
		"count":           len(payload.Records),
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
			&item.Input, &item.Output, &item.CR, &item.CW,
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
		resp.Totals.Total += item.Total
		resp.Totals.Cost += item.Cost
	}

	// 2. Query per-machine breakdown for this period (joined with machines metadata)
	mRows, err := db.Query(`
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
		WHERE u.date >= ? AND u.date <= ? AND u.total > 0
		GROUP BY u.machine
		ORDER BY cost DESC, tokens DESC
	`, startDate, endDate)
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

// /api/trend: daily (for day/week/month) or monthly (for year) buckets broken down by machine and client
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

	granularity := "day"
	keyExpr := "date"
	if strings.ToLower(period) == "year" {
		granularity = "month"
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
			}
			bucketMap[key] = b
		}
		return b
	}

	// Pre-seed continuous X-axis labels
	if granularity == "month" && len(startDate) >= 4 {
		y := startDate[:4]
		for m := 1; m <= 12; m++ {
			ensureBucket(fmt.Sprintf("%s-%02d", y, m))
		}
	} else if tStart, err1 := time.ParseInLocation("2006-01-02", startDate, serverLoc); err1 == nil {
		if tEnd, err2 := time.ParseInLocation("2006-01-02", endDate, serverLoc); err2 == nil {
			for cur, count := tStart, 0; !cur.After(tEnd) && count < 65; cur, count = cur.AddDate(0, 0, 1), count+1 {
				ensureBucket(cur.Format("2006-01-02"))
			}
		}
	}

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

	query := fmt.Sprintf(`
		SELECT %s AS bkey, machine, client, SUM(total) AS total, SUM(cost) AS cost
		FROM usage_records
		%s
		GROUP BY bkey, machine, client
		ORDER BY bkey
	`, keyExpr, where)

	rows, err := db.Query(query, args...)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"trend query failed: %v"}`, err), http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	for rows.Next() {
		var key, machine, client string
		var total int64
		var cost float64
		if err := rows.Scan(&key, &machine, &client, &total, &cost); err != nil {
			continue
		}
		b := ensureBucket(key)
		b.Total += total
		b.Cost += cost
		b.ByMachine[machine] += total
		b.ByClient[client] += total
		b.CostByMachine[machine] += cost
		b.CostByClient[client] += cost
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
		       e.client, e.model, e.input, e.output, e.cache_read, e.cache_write,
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
			&ev.Client, &ev.Model, &ev.Input, &ev.Output, &ev.CR, &ev.CW,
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
			       u.client, u.model, u.input, u.output, u.cache_read, u.cache_write, u.total, u.cost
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
					&ev.Client, &ev.Model, &ev.Input, &ev.Output, &ev.CR, &ev.CW, &ev.Total, &ev.Cost,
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

// /api/heatmap: per-day totals for the contribution heatmap (default last 372 days)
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

	where := "WHERE date >= ? AND date <= ?"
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

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"server_today": serverToday,
		"timezone":     serverTZ,
		"start_date":   startDate,
		"end_date":     endDate,
		"days":         list,
	})
}

func handleMachines(w http.ResponseWriter, r *http.Request) {
	rows, err := db.Query(`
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
		GROUP BY u.machine
		ORDER BY last_active_at DESC
	`)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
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

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(list)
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

	var err error
	db, err = initDB(dbPath)
	if err != nil {
		log.Fatalf("Database initialization failed: %v", err)
	}
	defer db.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("/", handleIndex)
	mux.HandleFunc("/healthz", handleHealth)
	mux.HandleFunc("/api/report", handleReport)
	mux.HandleFunc("/api/daily", handleDaily)
	mux.HandleFunc("/api/trend", handleTrend)
	mux.HandleFunc("/api/recent", handleRecent)
	mux.HandleFunc("/api/heatmap", handleHeatmap)
	mux.HandleFunc("/api/machines", handleMachines)

	server := &http.Server{
		Addr:         "0.0.0.0:" + port,
		Handler:      withCORS(mux),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		log.Printf("[tsusage-hub] server listening on http://0.0.0.0:%s (db: %s, tz: %s)", port, dbPath, serverTZ)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server failed: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Println("[tsusage-hub] shutting down...")
}

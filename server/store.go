package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct {
	db         *sql.DB
	eventTx    *sql.Tx // Used only by transaction-local copies.
	maxDevices int
}

const schema = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version INTEGER PRIMARY KEY,
	applied_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS snapshots (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	fetched_at TEXT NOT NULL,
	payload TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS settings (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS devices (
	device_id TEXT PRIMARY KEY,
	apns_token TEXT NOT NULL DEFAULT '',
	widget_token TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS events (
	event_key TEXT PRIMARY KEY,
	created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS pending_alerts (
	event_key TEXT NOT NULL,
	device_id TEXT NOT NULL,
	payload TEXT NOT NULL,
	PRIMARY KEY(event_key, device_id)
);
CREATE TABLE IF NOT EXISTS window_state (
	window_id TEXT PRIMARY KEY,
	used_percent REAL NOT NULL,
	resets_at TEXT,
	credits_available INTEGER,
	updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS poll_runs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	polled_at TEXT NOT NULL,
	success INTEGER NOT NULL,
	snapshot_changed INTEGER NOT NULL,
	duration_ms INTEGER NOT NULL,
	error TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS window_samples (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	provider_id TEXT NOT NULL,
	window_id TEXT NOT NULL,
	reset_epoch TEXT NOT NULL,
	sampled_at TEXT NOT NULL,
	used_percent REAL NOT NULL
);
CREATE INDEX IF NOT EXISTS window_samples_lookup
	ON window_samples(window_id, reset_epoch, sampled_at);
CREATE TABLE IF NOT EXISTS alert_rules (
	provider_id TEXT NOT NULL,
	window_id TEXT NOT NULL DEFAULT '',
	rule_json TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	PRIMARY KEY(provider_id, window_id)
);
CREATE TABLE IF NOT EXISTS alert_delivery_state (
	window_id TEXT NOT NULL,
	reset_epoch TEXT NOT NULL,
	policy_fingerprint TEXT NOT NULL,
	last_delivered_at TEXT NOT NULL,
	PRIMARY KEY(window_id, reset_epoch, policy_fingerprint)
);
CREATE TABLE IF NOT EXISTS device_test_results (
	device_id TEXT PRIMARY KEY,
	attempted_at TEXT NOT NULL,
	alert_attempted INTEGER NOT NULL,
	alert_accepted INTEGER NOT NULL,
	widget_attempted INTEGER NOT NULL,
	widget_accepted INTEGER NOT NULL,
	detail TEXT NOT NULL DEFAULT ''
);
`

// Stored sample timestamps are UTC RFC3339Nano. Pad fractional seconds to
// nine digits before comparing, including legacy rows with no fractional part.
const windowSampleTimeKey = "(substr(sampled_at,1,19) || '.' || substr(rtrim(substr(sampled_at,21),'Z') || '000000000',1,9))"
const windowSampleTimeLayout = "2006-01-02T15:04:05.000000000"
const pruneWindowSamplesSQL = `DELETE FROM window_samples WHERE ` + windowSampleTimeKey + ` < ?`

const CurrentSchemaVersion = 3

var defaultSettings = map[string]string{
	"poll_interval_minutes":           "5",
	"hidden_providers":                `[]`,
	"notifications_enabled":           "true",
	"early_threshold_pct":             "10",
	"danger_threshold_pct":            "10",
	"default_repeat_interval_minutes": "0",
	"quiet_hours":                     `{"enabled":false,"startMinute":1320,"endMinute":420,"timeZone":"UTC"}`,
}

func init() {
	order, err := json.Marshal(defaultProviderOrder)
	if err != nil {
		panic(err)
	}
	defaultSettings["provider_order"] = string(order)
}

const DefaultMaxDevices = 50

var ErrDeviceLimit = errors.New("registered device limit reached")

func OpenStore(dbPath string) (*Store, error) {
	return OpenStoreWithDeviceLimit(dbPath, DefaultMaxDevices)
}

// OpenStoreWithDeviceLimit caps new registrations while permitting token updates.
func OpenStoreWithDeviceLimit(dbPath string, maxDevices int) (*Store, error) {
	if maxDevices <= 0 {
		return nil, fmt.Errorf("store: device limit must be positive")
	}
	// Snapshots and device push tokens are sensitive. Ensure ordinary filesystem
	// database paths are never created with a process-default world-readable mode.
	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		file, err := os.OpenFile(dbPath, os.O_CREATE, 0600)
		if err != nil {
			return nil, fmt.Errorf("store: create db securely: %w", err)
		}
		if err := file.Close(); err != nil {
			return nil, fmt.Errorf("store: close db file: %w", err)
		}
		if err := os.Chmod(dbPath, 0600); err != nil {
			return nil, fmt.Errorf("store: secure db permissions: %w", err)
		}
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("store: open db: %w", err)
	}
	// Serialize access so concurrent writes wait instead of failing with SQLITE_BUSY.
	db.SetMaxOpenConns(1)
	tx, err := db.Begin()
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("store: begin migrations: %w", err)
	}
	// Keep schema a standalone SQL literal for restore and update fixtures.
	if _, err := tx.Exec(schema + `CREATE INDEX IF NOT EXISTS window_samples_expiry ON window_samples(` + windowSampleTimeKey + `);`); err != nil {
		tx.Rollback()
		db.Close()
		return nil, fmt.Errorf("store: apply schema: %w", err)
	}
	// Upgrade existing queues and delivery cadence atomically. Unknown-age legacy
	// deliveries expire immediately rather than replaying historical alerts.
	var version int
	if err := tx.QueryRow("SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&version); err != nil {
		tx.Rollback()
		db.Close()
		return nil, err
	}
	if version > CurrentSchemaVersion {
		tx.Rollback()
		db.Close()
		return nil, fmt.Errorf("store: schema version %d exceeds supported version %d", version, CurrentSchemaVersion)
	}
	if version < 2 {
		_, err := tx.Exec(`
			ALTER TABLE pending_alerts ADD COLUMN created_at INTEGER NOT NULL DEFAULT 0;
			ALTER TABLE alert_delivery_state RENAME TO legacy_alert_delivery_state;
			CREATE TABLE alert_delivery_state (
				device_id TEXT NOT NULL, window_id TEXT NOT NULL, reset_epoch TEXT NOT NULL,
				policy_fingerprint TEXT NOT NULL, last_delivered_at TEXT NOT NULL,
				PRIMARY KEY(device_id, window_id, reset_epoch, policy_fingerprint));
			INSERT INTO alert_delivery_state
				SELECT d.device_id, a.* FROM legacy_alert_delivery_state a CROSS JOIN devices d;
			DROP TABLE legacy_alert_delivery_state;
			CREATE INDEX pending_alerts_created ON pending_alerts(created_at);
		`)
		if err != nil {
			tx.Rollback()
			db.Close()
			return nil, err
		}
	}
	if version < 3 {
		// A generation identifies a device's lifetime, independent of token refreshes.
		if _, err := tx.Exec(`ALTER TABLE devices ADD COLUMN registration_generation TEXT NOT NULL DEFAULT '';
			UPDATE devices SET registration_generation = lower(hex(randomblob(16)));`); err != nil {
			tx.Rollback()
			db.Close()
			return nil, fmt.Errorf("store: migrate registration generations: %w", err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?) ON CONFLICT(version) DO NOTHING`, CurrentSchemaVersion, time.Now().UTC().Format(time.RFC3339)); err != nil {
		tx.Rollback()
		db.Close()
		return nil, fmt.Errorf("store: record schema migration: %w", err)
	}
	if err := tx.Commit(); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: commit migrations: %w", err)
	}
	s := &Store{db: db, maxDevices: maxDevices}
	if err := s.seedDefaultSettings(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) SchemaVersion() (int, error) {
	var version int
	if err := s.db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
		return 0, fmt.Errorf("store: schema version: %w", err)
	}
	return version, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) seedDefaultSettings() error {
	for key, value := range defaultSettings {
		_, err := s.db.Exec(
			`INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO NOTHING`,
			key, value,
		)
		if err != nil {
			return fmt.Errorf("store: seed setting %s: %w", key, err)
		}
	}
	return nil
}

func (s *Store) GetSetting(key string) (string, error) {
	var value string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if err != nil {
		return "", fmt.Errorf("store: get setting %s: %w", key, err)
	}
	return value, nil
}

type settingsDB interface {
	Exec(string, ...any) (sql.Result, error)
	Query(string, ...any) (*sql.Rows, error)
}

func (s *Store) withSettingsTransaction(fn func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: begin settings: %w", err)
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) SetSetting(key, value string) error {
	return setSetting(s.db, key, value)
}

func setSetting(db settingsDB, key, value string) error {
	_, err := db.Exec(
		`INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value,
	)
	if err != nil {
		return fmt.Errorf("store: set setting %s: %w", key, err)
	}
	return nil
}

func (s *Store) ListAlertOverrides() ([]AlertOverride, error) {
	return listAlertOverrides(s.db)
}

func listAlertOverrides(db settingsDB) ([]AlertOverride, error) {
	rows, err := db.Query(`SELECT provider_id, window_id, rule_json FROM alert_rules ORDER BY provider_id, window_id`)
	if err != nil {
		return nil, fmt.Errorf("store: list alert rules: %w", err)
	}
	defer rows.Close()
	var out []AlertOverride
	for rows.Next() {
		var providerID, windowID, raw string
		if err := rows.Scan(&providerID, &windowID, &raw); err != nil {
			return nil, fmt.Errorf("store: scan alert rule: %w", err)
		}
		var rule AlertRule
		if err := json.Unmarshal([]byte(raw), &rule); err != nil {
			return nil, fmt.Errorf("store: decode alert rule: %w", err)
		}
		o := AlertOverride{ProviderID: providerID, Rule: rule}
		if windowID != "" {
			o.WindowID = &windowID
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func (s *Store) ReplaceAlertOverrides(overrides []AlertOverride) error {
	return s.withSettingsTransaction(func(tx *sql.Tx) error {
		return replaceAlertOverrides(tx, overrides)
	})
}

func replaceAlertOverrides(tx *sql.Tx, overrides []AlertOverride) error {
	if _, err := tx.Exec(`DELETE FROM alert_rules`); err != nil {
		return fmt.Errorf("store: clear alert rules: %w", err)
	}
	for _, override := range overrides {
		windowID := ""
		if override.WindowID != nil {
			windowID = *override.WindowID
		}
		raw, _ := json.Marshal(override.Rule)
		if _, err := tx.Exec(`INSERT INTO alert_rules(provider_id,window_id,rule_json,updated_at) VALUES(?,?,?,?)`, override.ProviderID, windowID, string(raw), time.Now().UTC().Format(time.RFC3339)); err != nil {
			return fmt.Errorf("store: insert alert rule: %w", err)
		}
	}
	return nil
}

func (s *Store) DangerDeliveryDue(deviceID, windowID, resetEpoch, fingerprint string, now time.Time, interval time.Duration) (bool, error) {
	// A failed threshold alert or reminder already represents this danger period.
	// Keep retrying it instead of building a backlog on every poll.
	var pending bool
	if err := s.eventDB().QueryRow(`SELECT EXISTS (
		SELECT 1 FROM pending_alerts p JOIN devices d ON d.device_id = p.device_id
		WHERE d.apns_token != '' AND p.device_id = ? AND json_extract(p.payload, '$.WindowID') = ?
		AND json_extract(p.payload, '$.DangerResetEpoch') = ?
		AND json_extract(p.payload, '$.DangerPolicyFingerprint') = ?
	)`, deviceID, windowID, resetEpoch, fingerprint).Scan(&pending); err != nil {
		return false, fmt.Errorf("store: read pending danger delivery: %w", err)
	}
	if pending {
		return false, nil
	}
	var raw string
	err := s.eventDB().QueryRow(`SELECT last_delivered_at FROM alert_delivery_state WHERE device_id=? AND window_id=? AND reset_epoch=? AND policy_fingerprint=?`, deviceID, windowID, resetEpoch, fingerprint).Scan(&raw)
	if err != nil && err != sql.ErrNoRows {
		return false, fmt.Errorf("store: read danger delivery: %w", err)
	}
	if err == sql.ErrNoRows {
		return true, nil
	}
	if err == nil {
		last, parseErr := time.Parse(time.RFC3339Nano, raw)
		if parseErr != nil {
			return false, fmt.Errorf("store: parse danger delivery: %w", parseErr)
		}
		if interval <= 0 || now.Sub(last) < interval {
			return false, nil
		}
	}
	return true, nil
}

func (s *Store) RecordDangerDelivery(deviceID, windowID, resetEpoch, fingerprint string, now time.Time) error {
	_, err := s.eventDB().Exec(`INSERT INTO alert_delivery_state(device_id,window_id,reset_epoch,policy_fingerprint,last_delivered_at) SELECT ?,?,?,?,? WHERE EXISTS (SELECT 1 FROM devices WHERE device_id=?) ON CONFLICT(device_id,window_id,reset_epoch,policy_fingerprint) DO UPDATE SET last_delivered_at=excluded.last_delivered_at`, deviceID, windowID, resetEpoch, fingerprint, now.UTC().Format(time.RFC3339Nano), deviceID)
	if err != nil {
		return fmt.Errorf("store: record danger delivery: %w", err)
	}
	return nil
}

func (s *Store) AllSettings() (map[string]string, error) {
	return allSettings(s.db)
}

func allSettings(db settingsDB) (map[string]string, error) {
	rows, err := db.Query(`SELECT key, value FROM settings`)
	if err != nil {
		return nil, fmt.Errorf("store: list settings: %w", err)
	}
	defer rows.Close()

	out := make(map[string]string)
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, fmt.Errorf("store: scan setting: %w", err)
		}
		out[key] = value
	}
	return out, rows.Err()
}

func (s *Store) SaveSnapshot(fetchedAt time.Time, payload []byte) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: begin tx: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`INSERT INTO snapshots (fetched_at, payload) VALUES (?, ?)`, fetchedAt.Format(time.RFC3339), string(payload)); err != nil {
		return fmt.Errorf("store: insert snapshot: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM snapshots WHERE id NOT IN (SELECT id FROM snapshots ORDER BY id DESC LIMIT 1)`); err != nil {
		return fmt.Errorf("store: prune snapshots: %w", err)
	}
	return tx.Commit()
}

// SaveSnapshotWithForecasts records eligible history and the enriched latest
// snapshot in one transaction. A failed write therefore cannot leave samples
// ahead of the snapshot that produced them.
func (s *Store) SaveSnapshotWithForecasts(snap *Snapshot) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: begin snapshot forecast tx: %w", err)
	}
	defer tx.Rollback()

	if snap.Stale {
		clearForecasts(snap)
	} else {
		for pi := range snap.Providers {
			p := &snap.Providers[pi]
			if p.Stale || p.Error != "" {
				for wi := range p.Windows {
					p.Windows[wi].Forecast = nil
				}
				continue
			}
			for wi := range p.Windows {
				w := &p.Windows[wi]
				if w.ResetsAt != nil && !w.ResetsAt.After(snap.FetchedAt) {
					w.Forecast = nil
					w.PaceForecast = nil
					continue
				}
				pace := w.PaceForecast
				if pace == nil && w.ResetsAt != nil && w.WindowLabel != "" {
					pace = paceProjection(w.UsedPercent, *w.ResetsAt, w.WindowLabel, snap.FetchedAt)
				}
				if w.ResetsAt == nil {
					w.Forecast = pace
					continue
				}
				epoch := w.ResetsAt.UTC().Format(time.RFC3339)
				if _, err := tx.Exec(`INSERT INTO window_samples(provider_id, window_id, reset_epoch, sampled_at, used_percent) VALUES(?,?,?,?,?)`,
					p.ID, w.ID, epoch, snap.FetchedAt.UTC().Format(time.RFC3339Nano), w.UsedPercent); err != nil {
					return fmt.Errorf("store: insert window sample: %w", err)
				}
				history, err := forecastWindowTx(tx, w.ID, epoch, *w.ResetsAt, w.UsedPercent, snap.FetchedAt)
				if err != nil {
					return err
				}
				w.Forecast = preferForecast(pace, history, *w.ResetsAt)
				w.PaceForecast = nil
				if _, err := tx.Exec(`DELETE FROM window_samples WHERE window_id=? AND id NOT IN (SELECT id FROM window_samples WHERE window_id=? ORDER BY (`+windowSampleTimeKey+` <= ?) DESC, `+windowSampleTimeKey+` DESC, id DESC LIMIT 500)`, w.ID, w.ID, snap.FetchedAt.UTC().Format(windowSampleTimeLayout)); err != nil {
					return fmt.Errorf("store: cap window samples: %w", err)
				}
			}
		}
		cutoff := snap.FetchedAt.Add(-7 * 24 * time.Hour).UTC().Format(windowSampleTimeLayout)
		if _, err := tx.Exec(pruneWindowSamplesSQL, cutoff); err != nil {
			return fmt.Errorf("store: prune window samples: %w", err)
		}
	}
	payload, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("store: marshal enriched snapshot: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO snapshots(fetched_at,payload) VALUES(?,?)`, snap.FetchedAt.UTC().Format(time.RFC3339), string(payload)); err != nil {
		return fmt.Errorf("store: insert enriched snapshot: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM snapshots WHERE id NOT IN (SELECT id FROM snapshots ORDER BY id DESC LIMIT 1)`); err != nil {
		return fmt.Errorf("store: prune snapshots: %w", err)
	}
	return tx.Commit()
}

func clearForecasts(snap *Snapshot) {
	for pi := range snap.Providers {
		for wi := range snap.Providers[pi].Windows {
			snap.Providers[pi].Windows[wi].Forecast = nil
		}
	}
}

func (s *Store) SavePollOutcome(result PollResult) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: begin poll outcome: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(
		`INSERT INTO poll_runs (polled_at, success, snapshot_changed, duration_ms, error) VALUES (?, ?, ?, ?, ?)`,
		result.PolledAt.Format(time.RFC3339Nano), result.Success, result.SnapshotChanged, result.DurationMS, truncateDiagnostic(result.Error, 240),
	); err != nil {
		return fmt.Errorf("store: save poll outcome: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM poll_runs WHERE id NOT IN (SELECT id FROM poll_runs ORDER BY id DESC LIMIT 50)`); err != nil {
		return fmt.Errorf("store: prune poll outcomes: %w", err)
	}
	return tx.Commit()
}

func (s *Store) RecentPollOutcomes(limit int) ([]PollResult, error) {
	if limit < 1 || limit > 50 {
		limit = 50
	}
	rows, err := s.db.Query(
		`SELECT polled_at, success, snapshot_changed, duration_ms, error FROM (SELECT * FROM poll_runs ORDER BY id DESC LIMIT ?) ORDER BY id ASC`,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("store: recent poll outcomes: %w", err)
	}
	defer rows.Close()
	var results []PollResult
	for rows.Next() {
		var result PollResult
		var polledAt string
		if err := rows.Scan(&polledAt, &result.Success, &result.SnapshotChanged, &result.DurationMS, &result.Error); err != nil {
			return nil, fmt.Errorf("store: scan poll outcome: %w", err)
		}
		result.PolledAt, err = time.Parse(time.RFC3339Nano, polledAt)
		if err != nil {
			return nil, fmt.Errorf("store: parse poll outcome: %w", err)
		}
		results = append(results, result)
	}
	return results, rows.Err()
}

func (s *Store) LatestSnapshot() (fetchedAt time.Time, payload []byte, ok bool, err error) {
	var fetchedAtStr, payloadStr string
	row := s.db.QueryRow(`SELECT fetched_at, payload FROM snapshots ORDER BY id DESC LIMIT 1`)
	if scanErr := row.Scan(&fetchedAtStr, &payloadStr); scanErr != nil {
		if scanErr == sql.ErrNoRows {
			return time.Time{}, nil, false, nil
		}
		return time.Time{}, nil, false, fmt.Errorf("store: latest snapshot: %w", scanErr)
	}
	parsed, parseErr := time.Parse(time.RFC3339, fetchedAtStr)
	if parseErr != nil {
		return time.Time{}, nil, false, fmt.Errorf("store: parse fetched_at: %w", parseErr)
	}
	return parsed, []byte(payloadStr), true, nil
}

func (s *Store) UpsertDevice(deviceID, apnsToken, widgetToken string) error {
	return s.upsertDevice(deviceID, &apnsToken, &widgetToken)
}

// Nil tokens preserve existing values; pointers to empty strings clear them.
func (s *Store) upsertDevice(deviceID string, apnsToken, widgetToken *string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: begin upsert device: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM device_test_results WHERE device_id = ? AND EXISTS (
		SELECT 1 FROM devices WHERE device_id = ? AND (apns_token != COALESCE(?, apns_token) OR widget_token != COALESCE(?, widget_token))
	)`, deviceID, deviceID, apnsToken, widgetToken); err != nil {
		return fmt.Errorf("store: invalidate device test result: %w", err)
	}
	// Generate a new identity only on insertion; updates preserve the device lifetime.
	result, err := tx.Exec(
		`INSERT INTO devices (device_id, apns_token, widget_token, updated_at, registration_generation)
		 SELECT ?, COALESCE(?, ''), COALESCE(?, ''), ?, lower(hex(randomblob(16)))
		 WHERE (SELECT COUNT(*) FROM devices) < ? OR EXISTS (SELECT 1 FROM devices WHERE device_id = ?)
		 ON CONFLICT(device_id) DO UPDATE SET apns_token = COALESCE(?, devices.apns_token), widget_token = COALESCE(?, devices.widget_token), updated_at = excluded.updated_at`,
		deviceID, apnsToken, widgetToken, time.Now().UTC().Format(time.RFC3339Nano), s.maxDevices, deviceID, apnsToken, widgetToken,
	)
	if err != nil {
		return fmt.Errorf("store: upsert device: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: upsert device result: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("%w (maximum %d)", ErrDeviceLimit, s.maxDevices)
	}
	return tx.Commit()
}

type Device struct {
	DeviceID               string
	APNsToken              string
	WidgetToken            string
	UpdatedAt              time.Time
	registrationGeneration string
}

type DeviceTestResult struct {
	DeviceID        string
	AttemptedAt     time.Time
	AlertAttempted  bool
	AlertAccepted   bool
	WidgetAttempted bool
	WidgetAccepted  bool
	Detail          string
}

func (s *Store) SaveDeviceTestResult(device Device, result DeviceTestResult) error {
	_, err := s.db.Exec(`INSERT INTO device_test_results(device_id,attempted_at,alert_attempted,alert_accepted,widget_attempted,widget_accepted,detail) SELECT ?,?,?,?,?,?,? WHERE EXISTS (SELECT 1 FROM devices WHERE device_id=? AND registration_generation=? AND apns_token=? AND widget_token=?) ON CONFLICT(device_id) DO UPDATE SET attempted_at=excluded.attempted_at,alert_attempted=excluded.alert_attempted,alert_accepted=excluded.alert_accepted,widget_attempted=excluded.widget_attempted,widget_accepted=excluded.widget_accepted,detail=excluded.detail`, device.DeviceID, result.AttemptedAt.UTC().Format(time.RFC3339Nano), result.AlertAttempted, result.AlertAccepted, result.WidgetAttempted, result.WidgetAccepted, truncateDiagnostic(result.Detail, 240), device.DeviceID, device.registrationGeneration, device.APNsToken, device.WidgetToken)
	if err != nil {
		return fmt.Errorf("store: save device test result: %w", err)
	}
	return nil
}

func (s *Store) LatestDeviceTestResult(deviceID string) (DeviceTestResult, bool, error) {
	var result DeviceTestResult
	var raw string
	err := s.db.QueryRow(`SELECT device_id,attempted_at,alert_attempted,alert_accepted,widget_attempted,widget_accepted,detail FROM device_test_results WHERE device_id=?`, deviceID).Scan(&result.DeviceID, &raw, &result.AlertAttempted, &result.AlertAccepted, &result.WidgetAttempted, &result.WidgetAccepted, &result.Detail)
	if err == sql.ErrNoRows {
		return DeviceTestResult{}, false, nil
	}
	if err != nil {
		return DeviceTestResult{}, false, fmt.Errorf("store: latest device test: %w", err)
	}
	result.AttemptedAt, err = time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return DeviceTestResult{}, false, fmt.Errorf("store: parse device test: %w", err)
	}
	return result, true, nil
}

func (s *Store) GetDevice(deviceID string) (Device, bool, error) {
	var d Device
	var updatedAtStr string
	err := s.db.QueryRow(
		`SELECT device_id, apns_token, widget_token, updated_at, registration_generation FROM devices WHERE device_id = ?`,
		deviceID,
	).Scan(&d.DeviceID, &d.APNsToken, &d.WidgetToken, &updatedAtStr, &d.registrationGeneration)
	if err == sql.ErrNoRows {
		return Device{}, false, nil
	}
	if err != nil {
		return Device{}, false, fmt.Errorf("store: get device: %w", err)
	}
	d.UpdatedAt, err = time.Parse(time.RFC3339, updatedAtStr)
	if err != nil {
		return Device{}, false, fmt.Errorf("store: parse device updated_at: %w", err)
	}
	return d, true, nil
}

func (s *Store) ListDevices() ([]Device, error) {
	rows, err := s.eventDB().Query(`SELECT device_id, apns_token, widget_token, updated_at, registration_generation FROM devices`)
	if err != nil {
		return nil, fmt.Errorf("store: list devices: %w", err)
	}
	defer rows.Close()

	var devices []Device
	for rows.Next() {
		var d Device
		var updatedAtStr string
		if err := rows.Scan(&d.DeviceID, &d.APNsToken, &d.WidgetToken, &updatedAtStr, &d.registrationGeneration); err != nil {
			return nil, fmt.Errorf("store: scan device: %w", err)
		}
		d.UpdatedAt, err = time.Parse(time.RFC3339, updatedAtStr)
		if err != nil {
			return nil, fmt.Errorf("store: parse device updated_at: %w", err)
		}
		devices = append(devices, d)
	}
	return devices, rows.Err()
}

func (s *Store) DeleteDevice(deviceID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: begin delete device: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM devices WHERE device_id = ?`, deviceID); err != nil {
		return fmt.Errorf("store: delete device: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM device_test_results WHERE device_id = ?`, deviceID); err != nil {
		return fmt.Errorf("store: delete device test result: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM pending_alerts WHERE device_id = ?`, deviceID); err != nil {
		return fmt.Errorf("store: delete pending alerts: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM alert_delivery_state WHERE device_id = ?`, deviceID); err != nil {
		return fmt.Errorf("store: delete alert cadence: %w", err)
	}
	return tx.Commit()
}

func (s *Store) ClearAPNsToken(deviceID, failedToken string) error {
	_, err := s.db.Exec(`UPDATE devices SET apns_token = '', updated_at = ? WHERE device_id = ? AND apns_token = ?`, time.Now().UTC().Format(time.RFC3339), deviceID, failedToken)
	if err != nil {
		return fmt.Errorf("store: clear APNs token: %w", err)
	}
	return nil
}

func (s *Store) ClearWidgetToken(deviceID, failedToken, generation string) error {
	_, err := s.db.Exec(`UPDATE devices SET widget_token = '', updated_at = ? WHERE device_id = ? AND widget_token = ? AND registration_generation = ?`, time.Now().UTC().Format(time.RFC3339), deviceID, failedToken, generation)
	if err != nil {
		return fmt.Errorf("store: clear widget token: %w", err)
	}
	return nil
}

func (s *Store) EventNotified(eventKey string) (bool, error) {
	var exists int
	err := s.eventDB().QueryRow(`SELECT 1 FROM events WHERE event_key = ?`, eventKey).Scan(&exists)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: check event: %w", err)
	}
	return true, nil
}

func (s *Store) RecordEvent(eventKey string) error {
	_, err := s.eventDB().Exec(
		`INSERT INTO events (event_key, created_at) VALUES (?, ?) ON CONFLICT(event_key) DO NOTHING`,
		eventKey, time.Now().UTC().Format(time.RFC3339),
	)
	if err != nil {
		return fmt.Errorf("store: record event: %w", err)
	}
	return nil
}

type WindowState struct {
	WindowID         string
	UsedPercent      float64
	ResetsAt         *time.Time
	CreditsAvailable *int
	UpdatedAt        time.Time
}

func (s *Store) GetWindowState(windowID string) (WindowState, bool, error) {
	var ws WindowState
	var resetsAtStr sql.NullString
	var creditsAvailable sql.NullInt64
	var updatedAtStr string

	err := s.eventDB().QueryRow(
		`SELECT window_id, used_percent, resets_at, credits_available, updated_at FROM window_state WHERE window_id = ?`,
		windowID,
	).Scan(&ws.WindowID, &ws.UsedPercent, &resetsAtStr, &creditsAvailable, &updatedAtStr)
	if err == sql.ErrNoRows {
		return WindowState{}, false, nil
	}
	if err != nil {
		return WindowState{}, false, fmt.Errorf("store: get window state: %w", err)
	}

	if resetsAtStr.Valid {
		t, parseErr := time.Parse(time.RFC3339, resetsAtStr.String)
		if parseErr != nil {
			return WindowState{}, false, fmt.Errorf("store: parse window resets_at: %w", parseErr)
		}
		ws.ResetsAt = &t
	}
	if creditsAvailable.Valid {
		v := int(creditsAvailable.Int64)
		ws.CreditsAvailable = &v
	}
	ws.UpdatedAt, err = time.Parse(time.RFC3339, updatedAtStr)
	if err != nil {
		return WindowState{}, false, fmt.Errorf("store: parse window updated_at: %w", err)
	}
	return ws, true, nil
}

// SetCreditsState re-arms replenishment alerts on a decrease in the same
// transaction as the baseline update, so a restart cannot lose the re-arm.
func (s *Store) SetCreditsState(providerID string, count int) error {
	if s.eventTx != nil {
		return setCreditsState(s.eventTx, providerID, count)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := setCreditsState(tx, providerID, count); err != nil {
		return err
	}
	return tx.Commit()
}

func setCreditsState(tx *sql.Tx, providerID string, count int) error {
	windowID := creditsWindowID(providerID)
	var previous sql.NullInt64
	err := tx.QueryRow("SELECT credits_available FROM window_state WHERE window_id = ?", windowID).Scan(&previous)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("store: get previous credits: %w", err)
	}
	if previous.Valid && previous.Int64 > int64(count) {
		prefix := "credits:" + providerID + ":"
		if _, err := tx.Exec(
			`DELETE FROM events WHERE substr(event_key, 1, length(?)) = ?`,
			prefix, prefix,
		); err != nil {
			return fmt.Errorf("store: re-arm credit events: %w", err)
		}
	}
	return setWindowState(tx, WindowState{WindowID: windowID, CreditsAvailable: &count})
}

func (s *Store) SetWindowState(ws WindowState) error {
	return setWindowState(s.eventDB(), ws)
}

func setWindowState(db interface {
	Exec(string, ...any) (sql.Result, error)
}, ws WindowState) error {
	var resetsAtStr any
	if ws.ResetsAt != nil {
		resetsAtStr = ws.ResetsAt.Format(time.RFC3339Nano)
	}
	var creditsAvailable any
	if ws.CreditsAvailable != nil {
		creditsAvailable = *ws.CreditsAvailable
	}

	_, err := db.Exec(
		`INSERT INTO window_state (window_id, used_percent, resets_at, credits_available, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(window_id) DO UPDATE SET used_percent = excluded.used_percent, resets_at = excluded.resets_at,
			credits_available = excluded.credits_available, updated_at = excluded.updated_at`,
		ws.WindowID, ws.UsedPercent, resetsAtStr, creditsAvailable, time.Now().UTC().Format(time.RFC3339),
	)
	if err != nil {
		return fmt.Errorf("store: set window state: %w", err)
	}
	return nil
}

// eventDB keeps event claims, baselines and queued deliveries in one transaction.
func (s *Store) eventDB() interface {
	Exec(string, ...any) (sql.Result, error)
	QueryRow(string, ...any) *sql.Row
	Query(string, ...any) (*sql.Rows, error)
} {
	if s.eventTx != nil {
		return s.eventTx
	}
	return s.db
}

func (s *Store) enqueueAlert(event Event) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}
	_, err = s.eventDB().Exec(`INSERT INTO pending_alerts(event_key, device_id, payload, created_at)
        SELECT ?, device_id, ?, ? FROM devices WHERE apns_token != ''
		AND (? = '' OR device_id = ?)
        ON CONFLICT(event_key, device_id) DO NOTHING`, event.Key, string(payload), time.Now().Unix(), event.recipientID, event.recipientID)
	return err
}

type pendingAlert struct {
	Event                  Event
	DeviceID               string
	Token                  string
	RegistrationGeneration string
}

const pendingAlertRetention = 24 * time.Hour
const pendingAlertBatchSize = 100

func (s *Store) expireOldAlerts(now time.Time) error {
	// Reset expiry must run even when a provider is stale, absent or errored.
	_, err := s.eventDB().Exec(`DELETE FROM pending_alerts WHERE created_at <= ?
		OR (json_extract(payload, '$.Type') IN ('early_threshold', 'danger_threshold', 'danger_reminder')
			AND julianday(json_extract(payload, '$.ResetsAt')) <= julianday(?))`,
		now.Add(-pendingAlertRetention).Unix(), now.UTC().Format(time.RFC3339Nano))
	return err
}

func alertEligible(settings Settings, event Event, rule AlertRule) bool {
	if !settings.NotificationsEnabled || !rule.Enabled ||
		(event.Type == "danger_reminder" && rule.RepeatIntervalMinutes <= 0) {
		return false
	}
	for _, id := range settings.HiddenProviders {
		if canonicalProviderID(id) == canonicalProviderID(event.ProviderID) {
			return false
		}
	}
	return true
}

// Invalidate the whole queue in the same transaction as the preference update,
// not just the next delivery batch.
func invalidateIneligibleAlerts(tx *sql.Tx, settings Settings) error {
	if !settings.NotificationsEnabled {
		_, err := tx.Exec("DELETE FROM pending_alerts")
		return err
	}

	rows, err := tx.Query("SELECT rowid, payload FROM pending_alerts")
	if err != nil {
		return err
	}
	defer rows.Close()
	var ineligible []int64
	for rows.Next() {
		var id int64
		var payload string
		if err := rows.Scan(&id, &payload); err != nil {
			return err
		}
		var event Event
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			return err
		}
		if !alertEligible(settings, event, settings.EffectiveRule(event.ProviderID, event.WindowID)) {
			ineligible = append(ineligible, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range ineligible {
		if _, err := tx.Exec("DELETE FROM pending_alerts WHERE rowid = ?", id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) pendingAlerts() ([]pendingAlert, error) {
	if err := s.expireOldAlerts(time.Now()); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT p.payload, d.device_id, d.apns_token, d.registration_generation
        FROM pending_alerts p JOIN devices d ON d.device_id = p.device_id
        WHERE d.apns_token != '' ORDER BY p.rowid LIMIT ?`, pendingAlertBatchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var alerts []pendingAlert
	for rows.Next() {
		var alert pendingAlert
		var payload string
		if err := rows.Scan(&payload, &alert.DeviceID, &alert.Token, &alert.RegistrationGeneration); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(payload), &alert.Event); err != nil {
			return nil, err
		}
		alerts = append(alerts, alert)
	}
	return alerts, rows.Err()
}

func (s *Store) acknowledgeAlert(key, deviceID string) error {
	_, err := s.db.Exec(`DELETE FROM pending_alerts WHERE event_key = ? AND device_id = ?`, key, deviceID)
	return err
}

// completeAlert acknowledges a successful send and records its cadence atomically.
// A response for an earlier registration must not affect the current device.
func (s *Store) completeAlert(alert pendingAlert, now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`DELETE FROM pending_alerts WHERE event_key=? AND device_id=?
		AND EXISTS (SELECT 1 FROM devices WHERE device_id=? AND apns_token=? AND registration_generation=?)`,
		alert.Event.Key, alert.DeviceID, alert.DeviceID, alert.Token, alert.RegistrationGeneration)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 && alert.Event.DangerPolicyFingerprint != "" {
		local := *s
		local.eventTx = tx
		if err := local.RecordDangerDelivery(alert.DeviceID, alert.Event.WindowID, alert.Event.DangerResetEpoch, alert.Event.DangerPolicyFingerprint, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// deferAlerts moves failed deliveries behind the rest of the queue in order,
// without changing their payloads or retention deadlines. Call after network
// delivery so the single write transaction stays short.
func (s *Store) deferAlerts(alerts []pendingAlert) error {
	if len(alerts) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, alert := range alerts {
		if _, err := tx.Exec(`UPDATE pending_alerts
			SET rowid = (SELECT MAX(rowid) + 1 FROM pending_alerts)
			WHERE event_key = ? AND device_id = ?`, alert.Event.Key, alert.DeviceID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// rejectAlert clears a terminal token and its queued deliveries only if that
// token belongs to the same registration. A replacement token inherits the pending alert.
func (s *Store) rejectAlert(deviceID, token, generation string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec("UPDATE devices SET apns_token = '', updated_at = ? WHERE device_id = ? AND apns_token = ? AND registration_generation = ?", time.Now().UTC().Format(time.RFC3339), deviceID, token, generation)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		if _, err := tx.Exec("DELETE FROM pending_alerts WHERE device_id = ?", deviceID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Expire obsolete threshold events across the entire queue, including entries
// outside this cycle's bounded delivery batch.
func (s *Store) expireWindowAlerts(w Window, rule AlertRule) error {
	epoch := ""
	if w.ResetsAt != nil {
		epoch = w.ResetsAt.Format(time.RFC3339Nano)
	}
	_, err := s.eventDB().Exec(`DELETE FROM pending_alerts
		WHERE json_extract(payload, '$.WindowID') = ?
		AND json_extract(payload, '$.Type') IN ('early_threshold', 'danger_threshold', 'danger_reminder')
		AND (COALESCE(json_extract(payload, '$.ResetsAt'), '') != ?
			OR (json_extract(payload, '$.Type') = 'early_threshold' AND ? < ?)
			OR (json_extract(payload, '$.Type') IN ('danger_threshold', 'danger_reminder') AND ? > ?))`,
		w.ID, epoch,
		w.UsedPercent, rule.EarlyThresholdPct, w.RemainingPercent, rule.DangerThresholdPct)
	return err
}

// Resetless windows have no new reset epoch to re-arm threshold claims.
// Clear only recovered thresholds, in the same transaction as the baseline.
func (s *Store) rearmResetlessThresholds(w Window, rule AlertRule) error {
	_, err := s.eventDB().Exec(`DELETE FROM events
		WHERE (event_key = ? AND ? < ?)
			OR (event_key = ? AND ? > ?)`,
		eventKey("early", w.ID, nil), w.UsedPercent, rule.EarlyThresholdPct,
		eventKey("danger", w.ID, nil), w.RemainingPercent, rule.DangerThresholdPct)
	return err
}

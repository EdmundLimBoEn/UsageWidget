CREATE TABLE snapshots(id INTEGER PRIMARY KEY AUTOINCREMENT,fetched_at TEXT NOT NULL,payload TEXT NOT NULL);
CREATE TABLE settings(key TEXT PRIMARY KEY,value TEXT NOT NULL);
CREATE TABLE devices(device_id TEXT PRIMARY KEY,apns_token TEXT NOT NULL DEFAULT '',widget_token TEXT NOT NULL DEFAULT '',updated_at TEXT NOT NULL);
CREATE TABLE events(event_key TEXT PRIMARY KEY,created_at TEXT NOT NULL);
CREATE TABLE window_state(window_id TEXT PRIMARY KEY,used_percent REAL NOT NULL,resets_at TEXT,credits_available INTEGER,updated_at TEXT NOT NULL);
CREATE TABLE poll_runs(id INTEGER PRIMARY KEY AUTOINCREMENT,polled_at TEXT NOT NULL,success INTEGER NOT NULL,snapshot_changed INTEGER NOT NULL,duration_ms INTEGER NOT NULL,error TEXT NOT NULL DEFAULT '');

INSERT INTO snapshots(fetched_at,payload) VALUES('2026-07-19T00:00:00Z','{}');
INSERT INTO settings(key,value) VALUES('poll_interval_minutes','15');
INSERT INTO devices(device_id,apns_token,widget_token,updated_at) VALUES('phone','alert','widget','2026-07-19T00:00:00Z');
INSERT INTO events(event_key,created_at) VALUES('danger:legacy','2026-07-19T00:00:00Z');
INSERT INTO window_state(window_id,used_percent,updated_at) VALUES('codex.primary',42,'2026-07-19T00:00:00Z');

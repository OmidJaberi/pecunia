-- extra vault.json fields (e.g. "due-dates"), kept so export is lossless
CREATE TABLE IF NOT EXISTS asset_extras (
    asset_id TEXT PRIMARY KEY REFERENCES assets(id) ON DELETE CASCADE,
    data TEXT NOT NULL
);

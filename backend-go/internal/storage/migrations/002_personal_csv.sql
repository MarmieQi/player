CREATE TABLE player_ownership_challenges (
    actor TEXT NOT NULL,
    server_id TEXT NOT NULL REFERENCES log_sources(source_id),
    player_key TEXT NOT NULL,
    code_hash TEXT NOT NULL,
    expires_at INTEGER NOT NULL,
    PRIMARY KEY (actor, server_id)
) STRICT, WITHOUT ROWID;

CREATE TABLE player_ownership (
    actor TEXT NOT NULL,
    server_id TEXT NOT NULL REFERENCES log_sources(source_id),
    player_key TEXT NOT NULL,
    verified_at INTEGER NOT NULL,
    PRIMARY KEY (actor, server_id)
) STRICT, WITHOUT ROWID;

CREATE UNIQUE INDEX one_owner_per_game_account ON player_ownership(server_id, player_key);

-- Control-plane schema (Postgres 15+). The gateway is the only writer.
-- SQLite-compatible except for the JSONB/TIMESTAMPTZ types and BIGSERIAL.

CREATE TABLE IF NOT EXISTS api_keys (
    id          TEXT PRIMARY KEY,
    owner_id    TEXT        NOT NULL,
    name        TEXT        NOT NULL DEFAULT '',
    hash        TEXT        NOT NULL UNIQUE,      -- sha256(key), hex
    prefix      TEXT        NOT NULL,             -- "sp_live_ab12" for display
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_at  TIMESTAMPTZ,
    policy      TEXT        NOT NULL DEFAULT '',  -- JSON limits (egress, quota, idle, TTL); '' = none
    sandbox_id  TEXT        NOT NULL DEFAULT '',  -- set: the key only opens /mcp/{sandbox_id}
    parent_id   TEXT        NOT NULL DEFAULT '',  -- the key a bound key acts for
    last_used_at TIMESTAMPTZ,                     -- up to a minute old
    last_client TEXT        NOT NULL DEFAULT ''   -- JSON: the program that used it then
);
CREATE INDEX IF NOT EXISTS api_keys_owner ON api_keys (owner_id);

CREATE TABLE IF NOT EXISTS nodes (
    id              TEXT PRIMARY KEY,
    url             TEXT        NOT NULL,          -- how the gateway reaches safepitd (or tunnel id)
    runtime         TEXT        NOT NULL,          -- firecracker | gvisor | local
    capacity        INTEGER     NOT NULL DEFAULT 0,
    token_hash      TEXT        NOT NULL,          -- sha256 of the gateway->node token
    token_enc       TEXT,                          -- HA: node token encrypted at rest (AES-256-GCM)
    pending_token_hash TEXT     NOT NULL DEFAULT '', -- rotation: new token hash until first used
    pending_token_enc  TEXT,                       -- HA: pending token encrypted at rest
    pending_token_issued_at TIMESTAMPTZ,
    token_issued_at TIMESTAMPTZ,                   -- when the current token was issued
    token_rotate    BOOLEAN     NOT NULL DEFAULT false, -- rotate at next heartbeat
    state           TEXT        NOT NULL DEFAULT 'ready', -- ready | draining | offline | revoked
    cordoned        BOOLEAN     NOT NULL DEFAULT false, -- takes no new sandboxes
    features        TEXT        NOT NULL DEFAULT '', -- what it can do, comma separated
    resources       TEXT        NOT NULL DEFAULT '', -- what it has for sandboxes, JSON (proto.NodeResources)
    built           TEXT        NOT NULL DEFAULT '', -- the date of its version, RFC 3339
    sleep           TEXT        NOT NULL DEFAULT '', -- while all of its sandboxes are to sleep, JSON (gateway.nodeSleep)
    sandboxes       INTEGER     NOT NULL DEFAULT 0,
    version         TEXT        NOT NULL DEFAULT '',
    cpu_template    TEXT        NOT NULL DEFAULT '', -- snapshots restore only on equal templates
    snapshots_shared BOOLEAN    NOT NULL DEFAULT false, -- shared SnapshotStore (S3): cross-node fork
    last_heartbeat  TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS templates (
    id            TEXT PRIMARY KEY,
    name          TEXT        NOT NULL UNIQUE,
    rootfs_key    TEXT        NOT NULL,            -- S3 key of the ext4 rootfs
    kernel_key    TEXT        NOT NULL,
    snapshot_key  TEXT,                            -- pre-warmed snapshot prefix
    vcpus         INTEGER     NOT NULL DEFAULT 1,
    memory_mib    INTEGER     NOT NULL DEFAULT 512,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS sandboxes (
    id            TEXT PRIMARY KEY,
    owner_id      TEXT        NOT NULL,
    template_id   TEXT        NOT NULL REFERENCES templates (id),
    node_id       TEXT        REFERENCES nodes (id),
    runtime       TEXT        NOT NULL,
    state         TEXT        NOT NULL,            -- creating | running | paused | hibernated | destroyed | error | lost
    snapshot_key  TEXT,                            -- last snapshot (hibernate / fork source)
    parent_id     TEXT        REFERENCES sandboxes (id),
    metadata      JSONB       NOT NULL DEFAULT '{}',
    expires_at    TIMESTAMPTZ,                     -- timeout_sec reaper
    preview_auth  TEXT        NOT NULL DEFAULT 'public', -- public | token
    api_key_id    TEXT        NOT NULL DEFAULT '', -- key that created it
    egress_policy TEXT        NOT NULL DEFAULT '', -- JSON policy in force, credential values sealed; '' = unknown
    idle_pause_sec  INTEGER   NOT NULL DEFAULT 0,  -- 0 = the node's own threshold
    idle_delete_sec INTEGER   NOT NULL DEFAULT 0,  -- 0 = never
    state_reason  TEXT        NOT NULL DEFAULT '', -- why it is lost; '' = unknown
    agent_auth    TEXT        NOT NULL DEFAULT '', -- auth profiles it was given, comma separated
    desktop_link_gen BIGINT   NOT NULL DEFAULT 0,  -- raised to revoke the links to its desktop
    vcpus         INTEGER     NOT NULL DEFAULT 0,  -- its size; 0 = unknown
    memory_mib    INTEGER     NOT NULL DEFAULT 0,
    disk_mib      INTEGER     NOT NULL DEFAULT 0,
    stored_bytes  BIGINT      NOT NULL DEFAULT 0,  -- what it takes while it hibernates
    from_snapshot TEXT        NOT NULL DEFAULT '', -- the named snapshot it was made of
    suspended     TEXT        NOT NULL DEFAULT '', -- its node knows that the owner is suspended: node | paused | left
    told_state    TEXT        NOT NULL DEFAULT '', -- after the last of its events
    told_at       BIGINT      NOT NULL DEFAULT 0,  -- events.seq of that one
    name          TEXT        NOT NULL DEFAULT '', -- for people
    secret_state  INTEGER     NOT NULL DEFAULT 0,  -- 0 = secret_uses doesn't know it, 1 = it has its secrets as they are now, 2 = behind
    run           TEXT        NOT NULL DEFAULT '', -- JSON: how the command that it was made for goes
    end_reason    TEXT        NOT NULL DEFAULT '', -- exited: expires_at is there because the command has ended
    move_id       TEXT        NOT NULL DEFAULT '', -- the move to another node that is under way
    move_to       TEXT        NOT NULL DEFAULT '', -- that node
    moves         INTEGER     NOT NULL DEFAULT 0,  -- how often it has moved
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at    TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS sandboxes_owner_created ON sandboxes (owner_id, created_at, id) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS sandboxes_node_load ON sandboxes (node_id, state, deleted_at, vcpus, memory_mib, owner_id) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS sandboxes_api_key ON sandboxes (api_key_id) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS sandboxes_moving ON sandboxes (move_to) WHERE move_id <> '' AND deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS sandboxes_suspended ON sandboxes (id) WHERE suspended <> '' AND deleted_at IS NULL;

CREATE TABLE IF NOT EXISTS usage_events (
    id          BIGSERIAL PRIMARY KEY,
    sandbox_id  TEXT        NOT NULL,
    owner_id    TEXT        NOT NULL,
    kind        TEXT        NOT NULL,              -- create | exec | pause | resume | fork | destroy | cpu_ms | egress_bytes
    quantity    BIGINT      NOT NULL DEFAULT 1,
    at          TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS usage_events_owner_at ON usage_events (owner_id, at);
CREATE INDEX IF NOT EXISTS usage_events_sandbox ON usage_events (sandbox_id);

-- Gateway HA: replicas sharing this database, leader leases and the shared
-- rate-limit windows (see docs/ARCHITECTURE.md).
CREATE TABLE IF NOT EXISTS replicas (
    id             TEXT PRIMARY KEY,
    internal_addr  TEXT NOT NULL DEFAULT '',      -- relay Unix socket path
    started_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    heartbeat_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS leases (
    name       TEXT PRIMARY KEY,
    holder     TEXT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE TABLE IF NOT EXISTS rate_windows (
    key        TEXT NOT NULL,
    window_sec BIGINT NOT NULL,
    count      INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (key, window_sec)
);
-- Which gateway replica currently holds tunnel connections for a node.
CREATE TABLE IF NOT EXISTS node_routes (
    node_id    TEXT NOT NULL,
    replica_id TEXT NOT NULL,
    conns      INTEGER NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (node_id, replica_id)
);

-- Shared settings (HA): e.g. join_token_enc, the join token encrypted at rest.
CREATE TABLE IF NOT EXISTS settings (
    key    TEXT PRIMARY KEY,
    value  TEXT NOT NULL
);

-- Header values the egress proxy may inject, by name (sp secret). The value is
-- encrypted by the server.
CREATE TABLE IF NOT EXISTS secrets (
    owner_id    TEXT        NOT NULL,
    name        TEXT        NOT NULL,
    domain      TEXT        NOT NULL,
    header      TEXT        NOT NULL,
    value       TEXT        NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL,
    updated_at  TIMESTAMPTZ NOT NULL,
    version     BIGINT      NOT NULL DEFAULT 1,    -- goes up with every write
    PRIMARY KEY (owner_id, name)
);

-- Expiring join tokens; only the SHA-256 hash is stored.
CREATE TABLE IF NOT EXISTS join_tokens (
    id          TEXT PRIMARY KEY,
    token_hash  TEXT        NOT NULL UNIQUE,     -- sha256(token), hex
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at  TIMESTAMPTZ,                     -- NULL = never expires
    max_uses    INTEGER     NOT NULL DEFAULT 0,  -- 0 = unlimited
    uses        INTEGER     NOT NULL DEFAULT 0,
    revoked_at  TIMESTAMPTZ
);

-- Sessions of coding agents their owner logged in to (sp agent login), as an
-- archive the server encrypts. lease_sandbox_id is the one sandbox using a
-- session that only works in one place at a time.
CREATE TABLE IF NOT EXISTS auth_profiles (
    owner_id          TEXT        NOT NULL,
    agent             TEXT        NOT NULL,
    blob_enc          TEXT        NOT NULL,
    lease_sandbox_id  TEXT        NOT NULL DEFAULT '',
    created_at        TIMESTAMPTZ NOT NULL,
    updated_at        TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (owner_id, agent)
);

-- Named snapshots (sp snapshot): where the data of each one is, and what a
-- sandbox made from it needs. The data itself is in the snapshot store of the
-- nodes, under snapshots/<id>/.
CREATE TABLE IF NOT EXISTS snapshots (
    id            TEXT PRIMARY KEY,
    owner_id      TEXT        NOT NULL,
    name          TEXT        NOT NULL,
    api_key_id    TEXT        NOT NULL DEFAULT '',   -- key that made it
    node_id       TEXT        NOT NULL,              -- node that wrote it
    shared        BOOLEAN     NOT NULL DEFAULT false, -- in the store all nodes share
    runtime       TEXT        NOT NULL,
    cpu_template  TEXT        NOT NULL DEFAULT '',
    template_id   TEXT        NOT NULL,
    root_only     BOOLEAN     NOT NULL DEFAULT false, -- files only, no memory
    source_id     TEXT        NOT NULL DEFAULT '',   -- sandbox it was saved from
    image         TEXT        NOT NULL DEFAULT '',   -- OCI image it was imported from
    state         TEXT        NOT NULL,              -- creating | ready | error
    error         TEXT        NOT NULL DEFAULT '',
    vcpus         INTEGER     NOT NULL DEFAULT 0,
    memory_mib    INTEGER     NOT NULL DEFAULT 0,
    disk_mib      INTEGER     NOT NULL DEFAULT 0,
    size_bytes    BIGINT      NOT NULL DEFAULT 0,
    config        TEXT        NOT NULL DEFAULT '',   -- JSON: env of an image
    created_at    TIMESTAMPTZ NOT NULL,
    updated_at    TIMESTAMPTZ NOT NULL,
    UNIQUE (owner_id, name)
);

-- What was decided about an owner. One without a row has no limits of its own.
CREATE TABLE IF NOT EXISTS owners (
    id               TEXT PRIMARY KEY,
    limits           TEXT        NOT NULL DEFAULT '{}', -- JSON
    default_template TEXT        NOT NULL DEFAULT '',
    default_snapshot TEXT        NOT NULL DEFAULT '',
    default_vcpus      INTEGER   NOT NULL DEFAULT 0, -- 0: not said
    default_memory_mib INTEGER   NOT NULL DEFAULT 0,
    default_disk_mib   INTEGER   NOT NULL DEFAULT 0,
    suspended_reason TEXT        NOT NULL DEFAULT '',
    suspended_at     TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL,
    updated_at       TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS owners_suspended ON owners (id) WHERE suspended_at IS NOT NULL;

-- Tokens of the admin API. They are not API keys, and no API key is one.
CREATE TABLE IF NOT EXISTS admin_tokens (
    id           TEXT PRIMARY KEY,
    name         TEXT        NOT NULL,
    hash         TEXT        NOT NULL UNIQUE,     -- sha256(token), hex
    prefix       TEXT        NOT NULL,
    prev_hash    TEXT        NOT NULL DEFAULT '', -- the one before the last rotation
    prev_until   TIMESTAMPTZ,
    created_at   TIMESTAMPTZ NOT NULL,
    last_used_at TIMESTAMPTZ,
    revoked_at   TIMESTAMPTZ
);

-- What the nodes counted, by the hour. said_* is the total that a node reported
-- for the hour; active_ms and bytes_* are what counts for it. They differ when
-- the report came after the hour was final: then an hour that was still open
-- has the rest.
CREATE TABLE IF NOT EXISTS usage_hours (
    sandbox_id  TEXT        NOT NULL,
    hour        INTEGER     NOT NULL,              -- since 1970
    source      TEXT        NOT NULL,              -- <node id>/<id of the count>
    vcpus       INTEGER     NOT NULL,
    memory_mib  INTEGER     NOT NULL,
    owner_id    TEXT        NOT NULL,
    said_ms     BIGINT      NOT NULL,
    said_in     BIGINT      NOT NULL,
    said_out    BIGINT      NOT NULL,
    active_ms   BIGINT      NOT NULL,
    bytes_in    BIGINT      NOT NULL,
    bytes_out   BIGINT      NOT NULL,
    at          TIMESTAMPTZ NOT NULL,              -- of the last change
    PRIMARY KEY (sandbox_id, hour, source, vcpus, memory_mib)
);
CREATE INDEX IF NOT EXISTS usage_hours_hour ON usage_hours (hour);
CREATE INDEX IF NOT EXISTS usage_hours_owner ON usage_hours (owner_id, hour);

-- From when to when each sandbox had a disk of which size, in ms since 1970.
-- Triggers on sandboxes write it: disk_usage.go.
CREATE TABLE IF NOT EXISTS disk_spans (
    owner_id    TEXT COLLATE "C" NOT NULL,
    sandbox_id  TEXT COLLATE "C" NOT NULL,
    began       BIGINT      NOT NULL,
    ended       BIGINT,
    disk_mib    INTEGER     NOT NULL,
    PRIMARY KEY (owner_id, sandbox_id, began)
);
CREATE UNIQUE INDEX IF NOT EXISTS disk_spans_open ON disk_spans (sandbox_id) WHERE ended IS NULL;
CREATE INDEX IF NOT EXISTS disk_spans_ended ON disk_spans (ended) WHERE ended IS NOT NULL;

-- What happened, for the admin API to read in order: nothing comes behind an
-- event that was read. The one row of event_stream has the last seq that was
-- given out, and the last one whose event is deleted.
CREATE TABLE IF NOT EXISTS event_stream (
    id     INTEGER PRIMARY KEY CHECK (id = 1),
    last   BIGINT NOT NULL,
    pruned BIGINT NOT NULL
);
INSERT INTO event_stream (id, last, pruned) VALUES (1, 0, 0) ON CONFLICT (id) DO NOTHING;
CREATE TABLE IF NOT EXISTS events (
    seq        BIGINT PRIMARY KEY,
    id         TEXT        NOT NULL UNIQUE,
    type       TEXT        NOT NULL,
    owner_id   TEXT        NOT NULL,
    sandbox_id TEXT        NOT NULL,               -- '' when it isn't about the state of one
    state      TEXT        NOT NULL,               -- of the sandbox after it
    at         TIMESTAMPTZ NOT NULL,
    data       TEXT        NOT NULL                -- JSON
);
CREATE INDEX IF NOT EXISTS events_owner ON events (owner_id, seq);

-- The named secrets in the egress policy of a sandbox. Migration 28.
CREATE TABLE IF NOT EXISTS secret_uses (
    sandbox_id TEXT   NOT NULL,
    name       TEXT   NOT NULL,
    version    BIGINT NOT NULL,                    -- the one that its node has; 0 = it knows of none, -1 = not known
    written_at TIMESTAMPTZ,                        -- secrets.updated_at of that version
    error      TEXT   NOT NULL DEFAULT '',         -- why it can't have that version
    PRIMARY KEY (sandbox_id, name)
);
-- The account to use when only the agent is said. Accounts are rows of secrets
-- with the name "<agent>/<name>". Migration 29.
CREATE TABLE IF NOT EXISTS agent_defaults (
    owner_id TEXT NOT NULL,
    agent    TEXT NOT NULL,
    name     TEXT NOT NULL,
    PRIMARY KEY (owner_id, agent)
);
-- Sandboxes that wait for a free place, by seq for each owner. One with placed
-- is in sandboxes too, while it is being created. Migration 32.
CREATE TABLE IF NOT EXISTS sandbox_queue (
    sandbox_id  TEXT PRIMARY KEY,
    owner_id    TEXT        NOT NULL,
    seq         BIGINT      NOT NULL,
    sandbox     TEXT        NOT NULL,              -- JSON: what is shown of it
    key_max     INTEGER     NOT NULL DEFAULT 0,    -- max_concurrent of its key
    request     TEXT        NOT NULL,              -- encrypted
    expires_at  TIMESTAMPTZ NOT NULL,
    attempts    INTEGER     NOT NULL DEFAULT 0,
    retry_at    TIMESTAMPTZ,
    claim       TEXT        NOT NULL DEFAULT '',   -- of the gateway that works on it, until claim_until
    claim_until TIMESTAMPTZ,
    placed      BOOLEAN     NOT NULL DEFAULT false,
    placement   TEXT        NOT NULL DEFAULT ''    -- own | shared; '' = decided when it starts. Migration 49
);
-- What is left of own_nodes_rate, for all gateways together. Migration 49.
CREATE TABLE IF NOT EXISTS owner_traffic (
    owner_id   TEXT PRIMARY KEY,
    bytes_left DOUBLE PRECISION NOT NULL,          -- below 0: taken in advance
    at_us      BIGINT           NOT NULL           -- as of then, in microseconds since 1970
);
CREATE INDEX IF NOT EXISTS sandbox_queue_owner ON sandbox_queue (owner_id, seq);
CREATE INDEX IF NOT EXISTS sandboxes_secret_state ON sandboxes (secret_state) WHERE secret_state <> 1 AND deleted_at IS NULL;
-- What API keys were used for in the last day: logins of sp, MCP clients that
-- connected, and the tools they called. Migration 50.
CREATE TABLE IF NOT EXISTS key_activity (
    id         TEXT PRIMARY KEY,
    key_id     TEXT        NOT NULL,               -- of a token for one sandbox, the key it was made with
    token_id   TEXT        NOT NULL,               -- that token, or ''
    type       TEXT        NOT NULL,               -- login | connect | tool_call
    tool       TEXT        NOT NULL,
    sandbox_id TEXT        NOT NULL,
    ok         BOOLEAN     NOT NULL,
    client     TEXT        NOT NULL,               -- JSON, as last_client
    at         TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS key_activity_key ON key_activity (key_id, at, id);
CREATE INDEX IF NOT EXISTS key_activity_at ON key_activity (at);

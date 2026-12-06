ALTER TABLE cli_connect_requests ADD COLUMN callback_port INTEGER;
ALTER TABLE cli_connect_requests ADD COLUMN handoff_hash TEXT;
ALTER TABLE cli_connect_requests ADD COLUMN handoff_until BIGINT;
ALTER TABLE cli_connect_requests ADD COLUMN handoff_user BIGINT REFERENCES users(id) ON DELETE CASCADE;
ALTER TABLE cli_connect_requests ADD COLUMN handoff_epoch BIGINT;

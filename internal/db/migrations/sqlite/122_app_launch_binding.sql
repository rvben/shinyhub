-- SHA-256 of the nonce cookie of the browser that asked for the launch. Only
-- that browser may exchange the code. A row without one belongs to no browser
-- and is refused.
ALTER TABLE app_launch_codes ADD COLUMN binding_hash TEXT NOT NULL DEFAULT '';

-- A producer run that was cut off may have replaced its output without being
-- recorded. The mark says that the recorded publication no longer proves which
-- bundle and command the data came from; the next recorded publication clears it.
ALTER TABLE schedule_producer_state ADD COLUMN in_doubt INTEGER NOT NULL DEFAULT 0
    CHECK (in_doubt IN (0, 1));

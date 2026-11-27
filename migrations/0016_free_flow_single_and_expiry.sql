-- 0016: 畅饮改为仅限单人，并限定当日营业日（至次日北京时间 07:00）有效

ALTER TABLE order_free_flows
    ADD COLUMN IF NOT EXISTS expires_at timestamptz;

UPDATE order_free_flows
SET expires_at = (date_trunc('day', (started_at AT TIME ZONE 'UTC') + interval '1 hour') + interval '23 hours') AT TIME ZONE 'UTC'
WHERE expires_at IS NULL;

ALTER TABLE order_free_flows
    ALTER COLUMN expires_at SET DEFAULT ((date_trunc('day', (now() AT TIME ZONE 'UTC') + interval '1 hour') + interval '23 hours') AT TIME ZONE 'UTC'),
    ALTER COLUMN expires_at SET NOT NULL;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'order_free_flows_window_valid' AND conrelid = 'order_free_flows'::regclass) THEN
        ALTER TABLE order_free_flows
            ADD CONSTRAINT order_free_flows_window_valid CHECK (expires_at > started_at) NOT VALID;
        ALTER TABLE order_free_flows VALIDATE CONSTRAINT order_free_flows_window_valid;
    END IF;
END $$;

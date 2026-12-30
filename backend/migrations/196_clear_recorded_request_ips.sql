-- Clear previously recorded client request IPs from request log tables
-- as part of the smooth migration to default record_request_ip = false.
-- This migration runs once via schema_migrations; if record_request_ip is
-- already 'true' (or enabled later by an admin), recorded IPs are preserved.
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_schema = 'public' AND table_name = 'settings'
    ) THEN
        INSERT INTO settings (key, value, updated_at)
        VALUES ('record_request_ip', 'false', NOW())
        ON CONFLICT (key) DO NOTHING;

        IF EXISTS (
            SELECT 1 FROM settings
            WHERE key = 'record_request_ip' AND value = 'true'
        ) THEN
            RETURN;
        END IF;
    END IF;

    IF EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'public' AND table_name = 'usage_logs' AND column_name = 'ip_address'
    ) THEN
        UPDATE usage_logs SET ip_address = NULL WHERE ip_address IS NOT NULL;
    END IF;

    IF EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'public' AND table_name = 'ops_error_logs' AND column_name = 'client_ip'
    ) THEN
        UPDATE ops_error_logs SET client_ip = NULL WHERE client_ip IS NOT NULL;
    END IF;
END $$;

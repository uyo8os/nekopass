ALTER TABLE nodes
 ADD COLUMN exit_tcp_brutal_enabled boolean NOT NULL DEFAULT false,
 ADD COLUMN client_tcp_brutal_status jsonb,
 ADD COLUMN exit_tcp_brutal_status jsonb;
CREATE TRIGGER exit_tcp_brutal_changed AFTER UPDATE OF exit_tcp_brutal_enabled ON nodes
 FOR EACH ROW WHEN (OLD.exit_tcp_brutal_enabled IS DISTINCT FROM NEW.exit_tcp_brutal_enabled)
 EXECUTE FUNCTION static_config_changed();
INSERT INTO schema_version VALUES(56);

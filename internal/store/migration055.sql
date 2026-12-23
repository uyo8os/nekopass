ALTER TABLE node_groups ADD COLUMN assist_pause jsonb NOT NULL DEFAULT '{"enabled":false}';

-- A delayed report must retain the ingress group of its original route.
ALTER TABLE billing_routes ADD COLUMN ingress_group_id bigint NOT NULL DEFAULT 0;
ALTER TABLE billing_routes DROP CONSTRAINT billing_routes_node_id_rule_id_egress_id_rate_key;
ALTER TABLE billing_routes ADD UNIQUE(node_id,rule_id,egress_id,rate,ingress_group_id);

-- This short-lived observation data is independent of the billing ledger.
CREATE TABLE ingress_pause_state (
 node_id bigint NOT NULL, group_id bigint NOT NULL,
 started bigint NOT NULL DEFAULT 0, sampled bigint NOT NULL DEFAULT 0,
 window_bytes bigint NOT NULL DEFAULT 0, high_seconds integer NOT NULL DEFAULT 0,
 bytes_per_second bigint NOT NULL DEFAULT 0, last_trigger bigint NOT NULL DEFAULT 0,
 pause_until bigint NOT NULL DEFAULT 0, recovering boolean NOT NULL DEFAULT false,
 PRIMARY KEY(node_id,group_id),
 FOREIGN KEY(group_id,node_id) REFERENCES node_group_members(group_id,node_id) ON DELETE CASCADE
);
CREATE INDEX ingress_pause_group ON ingress_pause_state(group_id);
CREATE TABLE ingress_pause_samples (
 node_id bigint NOT NULL, group_id bigint NOT NULL, second_at bigint NOT NULL,
 bytes bigint NOT NULL, counted bigint NOT NULL DEFAULT 0,
 PRIMARY KEY(node_id,group_id,second_at),
 FOREIGN KEY(node_id,group_id) REFERENCES ingress_pause_state ON DELETE CASCADE
);
CREATE INDEX ingress_pause_pending ON ingress_pause_samples(node_id,group_id,second_at) WHERE bytes<>counted;

CREATE FUNCTION reset_ingress_pause() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_TABLE_NAME='node_group_members' THEN
  INSERT INTO ingress_pause_state(node_id,group_id)
  SELECT NEW.node_id, g.id FROM node_groups g WHERE g.id=NEW.group_id AND g.enabled
   AND g.group_type='ingress' AND g.assist_pause->>'enabled'='true';
 ELSE
  DELETE FROM ingress_pause_state WHERE group_id=NEW.id;
  IF NEW.enabled AND NEW.group_type='ingress' AND NEW.assist_pause->>'enabled'='true' THEN
   INSERT INTO ingress_pause_state(node_id,group_id)
    SELECT node_id,group_id FROM node_group_members WHERE group_id=NEW.id;
  END IF;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER init_ingress_pause AFTER INSERT ON node_group_members
 FOR EACH ROW EXECUTE FUNCTION reset_ingress_pause();
CREATE TRIGGER reset_ingress_pause AFTER UPDATE OF enabled,group_type,assist_pause ON node_groups
 FOR EACH ROW WHEN (OLD.enabled IS DISTINCT FROM NEW.enabled OR OLD.group_type IS DISTINCT FROM NEW.group_type
 OR OLD.assist_pause IS DISTINCT FROM NEW.assist_pause) EXECUTE FUNCTION reset_ingress_pause();
INSERT INTO schema_version VALUES(55);

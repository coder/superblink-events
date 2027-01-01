ALTER TABLE faucet_event_lines
  DROP CONSTRAINT faucet_event_lines_kind_check,
  DROP CONSTRAINT faucet_event_lines_target_id_check,
  ADD CONSTRAINT faucet_event_lines_kind_check CHECK (kind IN ('repo', 'owner')),
  ADD CONSTRAINT faucet_event_lines_target_id_check CHECK (target_id > 0);

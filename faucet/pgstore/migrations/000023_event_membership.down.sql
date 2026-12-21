DROP FUNCTION faucet_matches_membership(bigint, bigint, boolean, boolean);
DROP TRIGGER faucet_record_event_membership ON faucet_events;
DROP FUNCTION faucet_record_event_membership();
DROP TABLE faucet_event_membership;
DROP TABLE faucet_org_members;

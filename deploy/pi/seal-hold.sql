-- The hold of deploy/pi/accept-voice.sh --step seal-retry, in the unit's own database: a trigger
-- that refuses one change alone, the end of the open join of one test agent (joined_agents.left_at,
-- which is NULL while the join is open). While it stands, the end of the meeting that agent joined
-- cannot seal the meeting's lines (internal/voice/joined_agents.go, SessionSealed), so the
-- meeting's refinement waits for them (internal/session/manager.go, awaitSessionSealed) until the
-- step stops the unit. No other agent's join and no other table is touched.
--
-- @AGENT@ is the test agent's Envoy session id. The step puts it here only after it has checked
-- that the id holds letters, digits, '.', '_', ':' and '-' alone, so it cannot end the quoted
-- string. The trigger's name is fixed and used by nothing else: the step drops it by that name at
-- its start, with the unit stopped, in case a killed run left it, and at its exit.
-- cmd/ghost-wispr/seal_hold_step_test.go runs this file on a real unit.
CREATE TRIGGER accept_voice_seal_retry_hold
BEFORE UPDATE OF left_at ON joined_agents
WHEN OLD.agent = '@AGENT@' AND OLD.left_at IS NULL AND NEW.left_at IS NOT NULL
BEGIN
  SELECT RAISE(ABORT, 'accept-voice seal-retry holds the end of this join');
END;

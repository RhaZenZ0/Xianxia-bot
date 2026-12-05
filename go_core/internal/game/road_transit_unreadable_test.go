package game

import (
	"encoding/json"
	"testing"
)

// An unreadable journey row is no journey (v1.41).
//
// `ensureRoadTransitReadyTx` runs before every mutation a player makes, and it
// answered an error for a `road_transit:<id>` row it could not decode - so one
// damaged row refused every action that cultivator ever took again, the reset
// that would have cleared it included, and the travel status read errored
// beside it. A lock on state only an action can clear fails towards play
// (rc.41, rc.56): the row goes, and the action proceeds. Driven through the
// engine's own dispatch and read back on a fresh connection (rc.38).
func TestAnUnreadableJourneyDoesNotRefuseEveryAction(t *testing.T) {
	path := setupSupportVoteDB(t)
	batch4Exec(t, path, `INSERT INTO world_state(key,value_json,updated_at) VALUES(?,?,0)`, roadTransitStateKey(42), `{not json`)

	if _, err := supportVoteClaim(t, path, "claim-behind-a-damaged-journey"); err != nil {
		t.Fatalf("a damaged journey row refused an unrelated action: %v", err)
	}
	if left := supportScalar(t, path, `SELECT COUNT(*) FROM world_state WHERE key=?`, roadTransitStateKey(42)); left != 0 {
		t.Fatalf("the damaged journey row is still there (%d), so the next action meets it again", left)
	}
}

func TestAnUnreadableJourneyReadsAsNotTravelling(t *testing.T) {
	path := setupSupportVoteDB(t)
	batch4Exec(t, path, `INSERT INTO world_state(key,value_json,updated_at) VALUES(?,?,0)`, roadTransitStateKey(42), `{not json`)

	out, err := ApplyWithWorld(path, batch4WorldPath(t), ActionRequest{
		APIVersion: authoritativeAPIVersion,
		Operation:  "exploration.travel_status",
		ActorID:    42,
		Payload:    json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatalf("the travel status read errored over a damaged journey row: %v", err)
	}
	result, ok := out.Result.(map[string]any)
	if !ok {
		t.Fatalf("exploration.travel_status result type %T", out.Result)
	}
	if travelling, _ := result["traveling"].(bool); travelling {
		t.Fatalf("a journey nobody can read was reported as under way: %v", result)
	}
}

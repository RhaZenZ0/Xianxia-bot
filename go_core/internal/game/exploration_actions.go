package game

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"xianxia/core/internal/eventledger"
	"xianxia/core/internal/gamerng"
	"xianxia/core/internal/storage"
	"xianxia/core/internal/worlddata"
)

// explorationPayload names the event an explore may spawn. Whether unexpected
// events run at all and how likely one is used to ride here from the bot's
// settings (v1.36.0): the engine reads world_state.automation_settings and
// UNEXPECTED_EVENT_CHANCE_PERCENT itself.
type explorationPayload struct {
	GameMinute int64  `json:"game_minute"`
	EventKey   string `json:"event_key"`
}

// The chance, in percent, that an explore rolls an unexpected event: the
// operator's UNEXPECTED_EVENT_CHANCE_PERCENT, 0 to 100, else 28 - the default
// the bot's Settings carried until v1.36.0, when the bot stopped sending it.
const unexpectedEventChanceDefault = int64(28)

func unexpectedEventChanceFromEnv() int {
	chance := boundedEnvValue(os.Getenv("UNEXPECTED_EVENT_CHANCE_PERCENT"), unexpectedEventChanceDefault, 0, 100)
	// boundedEnvValue holds it to 0..100; narrowToInt is the one door every
	// 64-bit read takes to an int, and the one CodeQL reads as a bound.
	return narrowToInt(chance)
}

type travelPayload struct {
	Destination string `json:"destination"`
	Mode        string `json:"mode"`
	GameMinute  int64  `json:"game_minute"`
}

type huntPayload struct {
	GameMinute int64 `json:"game_minute"`
}

type canonicalReward struct {
	Cultivation  int64
	SpiritStones int64
	InsightXP    int64
	Items        map[string]int64
}

func mapInt64(v any) int64 { return storage.ParseInt(v) }

func mapItems(v any) map[string]int64 {
	out := map[string]int64{}
	switch x := v.(type) {
	case map[string]any:
		for k, raw := range x {
			out[k] = storage.ParseInt(raw)
		}
	case map[string]int64:
		for k, raw := range x {
			out[k] = raw
		}
	}
	return out
}

func rewardFromMap(v map[string]any) canonicalReward {
	if v == nil {
		return canonicalReward{Items: map[string]int64{}}
	}
	return canonicalReward{
		Cultivation:  storage.ParseInt(v["cultivation"]),
		SpiritStones: storage.ParseInt(v["spirit_stones"]),
		InsightXP:    storage.ParseInt(v["insight_xp"]),
		Items:        mapItems(v["items"]),
	}
}

// Returns the cultivation awarded and the insight actually granted. The
// second is not always `reward.InsightXP`: since v1.0.0-rc.58 insight goes
// through `grantInsightXPTx`, which applies `insight_gain`, so a caller
// reporting the base would under-report what it just paid.
func applyCanonicalRewardTx(conn *storage.Conn, catalog worlddata.Catalog, userID int64, c mechanicsCharacter, reward canonicalReward, eventType string, now float64) (int64, int64, error) {
	awarded := reward.Cultivation
	if awarded < 0 {
		awarded = 0
	}
	cap, err := phaseCost(catalog.Realms, c.RealmIndex, c.Phase)
	if err != nil {
		return 0, 0, err
	}
	var currentCultivation int64
	currentRes, err := conn.Execute(`SELECT cultivation FROM characters WHERE user_id=?`, []any{userID})
	if err != nil {
		return 0, 0, err
	}
	currentRow := firstRowMap(currentRes)
	if currentRow == nil {
		return 0, 0, fmt.Errorf("character not found")
	}
	currentCultivation = mapInt64(currentRow["cultivation"])
	room := cap - currentCultivation
	if room < 0 {
		room = 0
	}
	if awarded > room {
		awarded = room
	}
	if _, err = conn.Execute(`UPDATE characters SET cultivation=cultivation+?,updated_at=? WHERE user_id=?`, []any{awarded, now, userID}); err != nil {
		return 0, 0, err
	}
	// Insight through its one door (v1.0.0-rc.58), which is why the combined
	// UPDATE above is split: cultivation is a flat award and insight is not.
	insightGranted, err := grantInsightXPTx(conn, userID, reward.InsightXP, now)
	if err != nil {
		return 0, 0, err
	}
	if reward.SpiritStones != 0 {
		if _, err = characterWalletDeltaTx(conn, catalog, userID, reward.SpiritStones, now); err != nil {
			return 0, 0, err
		}
	}
	for item, qty := range reward.Items {
		if qty <= 0 {
			continue
		}
		if _, err = conn.Execute(`INSERT INTO inventory(user_id,item_id,quantity) VALUES(?,?,?) ON CONFLICT(user_id,item_id) DO UPDATE SET quantity=quantity+excluded.quantity`, []any{userID, item, qty}); err != nil {
			return 0, 0, err
		}
	}
	payload, _ := json.Marshal(map[string]any{"cultivation": awarded, "spirit_stones": reward.SpiritStones, "insight_xp": insightGranted, "items": reward.Items})
	if _, err = conn.Execute(`INSERT INTO event_log(user_id,event_type,payload_json,created_at) VALUES(?,?,?,?)`, []any{userID, eventType, string(payload), now}); err != nil {
		return 0, 0, err
	}
	return awarded, insightGranted, nil
}

func stringInList(xs []string, needle string) bool {
	for _, x := range xs {
		if x == needle {
			return true
		}
	}
	return false
}

func currentWorld(c mechanicsCharacter, catalog worlddata.Catalog) string {
	if loc, ok := catalog.Locations[c.Location]; ok && strings.TrimSpace(loc.World) != "" {
		return loc.World
	}
	idx := c.RealmIndex
	if idx < 0 {
		idx = 0
	}
	if idx >= int64(len(catalog.Realms)) {
		idx = int64(len(catalog.Realms) - 1)
	}
	if idx >= 0 && idx < int64(len(catalog.Realms)) {
		return catalog.Realms[idx].World
	}
	return "Mortal World"
}

// realmHubOf is the capital of a world - the one place in it that is always
// known and always reachable. Map iteration is unordered, so a world with two
// capitals would otherwise answer differently on different runs; the lowest
// name wins, which is arbitrary but stable.
func realmHubOf(catalog worlddata.Catalog, world string) string {
	hub := ""
	for name, loc := range catalog.Locations {
		if loc.World != world || !loc.RealmHub {
			continue
		}
		if hub == "" || name < hub {
			hub = name
		}
	}
	return hub
}

func worldMinRealm(catalog worlddata.Catalog, world string) int64 {
	var best int64 = 1 << 62
	for _, loc := range catalog.Locations {
		if loc.World == world && loc.RealmHub {
			if loc.MinRealmIndex < best {
				best = loc.MinRealmIndex
			}
		}
	}
	if best != 1<<62 {
		return best
	}
	for _, loc := range catalog.Locations {
		if loc.World == world && loc.MinRealmIndex < best {
			best = loc.MinRealmIndex
		}
	}
	if best == 1<<62 {
		return 0
	}
	return best
}

type roadTravelProfile struct {
	TravelMinutes   int64
	DangerScore     int64
	EncounterChance int64
	Mode            string
	Mount           string
}

// How a cultivator crosses ground, which in this genre is a question of realm
// before it is a question of roads.
//
// Until now it was neither: every journey was a walk whose length came from
// the terrain and was shortened by at most a third for realm, so an Ascension
// Realm cultivator and a mortal porter crossed the same valley at broadly the
// same speed, and a flying sword was a thing the setting had and the game did
// not.
//
//   - Below Core Formation nobody leaves the ground unaided. They walk, unless
//     they are carrying something that flies for them.
//   - From Core Formation a cultivator flies - on a sword, by preference,
//     because it carries you there and is still a sword when you arrive.
//   - At the top of the mortal world and above, distance stops being crossed
//     and starts being folded.
//
// A flying artifact sets the realm a rider *travels* at, which is the whole
// point of one: it is how a Qi Refining disciple gets off the road at all.
const (
	travelFlightRealm = 3 // Core Formation
	travelFoldRealm   = 7 // Ascension Realm
)

type travelMode struct {
	Name       string
	Divisor    int64
	DangerDrop int64
}

func travelModeFor(effectiveRealm int64) travelMode {
	switch {
	case effectiveRealm >= travelFoldRealm:
		return travelMode{Name: "folding space", Divisor: 8, DangerDrop: 25}
	case effectiveRealm >= travelFlightRealm:
		return travelMode{Name: "flying", Divisor: 3, DangerDrop: 10}
	default:
		return travelMode{Name: "on foot", Divisor: 1}
	}
}

// bestFlightArtifact is the fastest thing a cultivator has that flies, as the
// realm it carries them at and the words for it. Nothing to hand, or nothing
// better than they already are, and they travel as themselves.
//
// It looks in two places, and the second is not an optimisation. A flying
// sword is a weapon as well as a mount, and `equipment.bind` *removes* the
// item from the inventory to make it an equipment instance - so a sword read
// only off `inventory` would stop flying the moment its owner bound it, which
// is precisely backwards: binding it is what makes it theirs. A broken one
// carries nobody.
func bestFlightArtifact(conn *storage.Conn, catalog worlddata.Catalog, userID int64) (int64, string, error) {
	res, err := conn.Execute(`SELECT item_id FROM inventory WHERE user_id=? AND quantity>0
        UNION SELECT item_id FROM equipment_instances WHERE user_id=? AND durability>0`,
		[]any{userID, userID})
	if err != nil {
		return 0, "", err
	}
	best, name := int64(0), ""
	for _, row := range res.Rows {
		item, _, ok := itemDef(catalog, fmt.Sprint(row[0]))
		if !ok || item.Flight <= best {
			continue
		}
		best, name = item.Flight, item.FlightName
		if name == "" {
			name = item.Name
		}
	}
	return best, name, nil
}

var roadEncounterIntn = gamerng.Intn

func roadTerrainTravelMinutes(terrain string) int64 {
	terrain = strings.ToLower(strings.TrimSpace(terrain))
	switch {
	case strings.Contains(terrain, "imperial"), strings.Contains(terrain, "trade road"):
		return 45
	case strings.Contains(terrain, "river"), strings.Contains(terrain, "plain"):
		return 60
	case strings.Contains(terrain, "forest"), strings.Contains(terrain, "valley"):
		return 80
	case strings.Contains(terrain, "fortified"), strings.Contains(terrain, "dry"):
		return 75
	case strings.Contains(terrain, "mountain"), strings.Contains(terrain, "highland"):
		return 105
	case strings.Contains(terrain, "peak"), strings.Contains(terrain, "wind"):
		return 95
	case strings.Contains(terrain, "volcan"), strings.Contains(terrain, "forge"):
		return 110
	case strings.Contains(terrain, "wetland"), strings.Contains(terrain, "marsh"), strings.Contains(terrain, "mist"):
		return 115
	default:
		return 75
	}
}

func roadTerrainDanger(terrain string) int64 {
	terrain = strings.ToLower(strings.TrimSpace(terrain))
	switch {
	case strings.Contains(terrain, "imperial"):
		return 6
	case strings.Contains(terrain, "trade road"):
		return 9
	case strings.Contains(terrain, "river"), strings.Contains(terrain, "plain"):
		return 12
	case strings.Contains(terrain, "fortified"), strings.Contains(terrain, "dry"):
		return 15
	case strings.Contains(terrain, "forest"), strings.Contains(terrain, "valley"):
		return 18
	case strings.Contains(terrain, "peak"), strings.Contains(terrain, "wind"):
		return 22
	case strings.Contains(terrain, "mountain"), strings.Contains(terrain, "highland"):
		return 24
	case strings.Contains(terrain, "wetland"), strings.Contains(terrain, "marsh"), strings.Contains(terrain, "mist"):
		return 27
	case strings.Contains(terrain, "volcan"), strings.Contains(terrain, "forge"):
		return 30
	default:
		return 16
	}
}

func roadWorldTravelBonus(world string) int64 {
	switch world {
	case "Spiritual World":
		return 15
	case "Immortal World":
		return 30
	case "Celestial World":
		return 45
	default:
		return 0
	}
}

func roadWorldDangerBonus(world string) int64 {
	switch world {
	case "Spiritual World":
		return 3
	case "Immortal World":
		return 6
	case "Celestial World":
		return 9
	default:
		return 0
	}
}

func canonicalRoadTravelProfile(origin, destination worlddata.LocationDefinition, realmIndex int64) roadTravelProfile {
	return canonicalRoadTravelProfileRiding(origin, destination, realmIndex, realmIndex, "")
}

// canonicalRoadTravelProfileRiding is the profile for a cultivator who may be
// carrying something that flies: `ridingRealm` is the realm they cross ground
// at, which is their own unless an artifact is doing the flying.
func canonicalRoadTravelProfileRiding(origin, destination worlddata.LocationDefinition, realmIndex, ridingRealm int64, mount string) roadTravelProfile {
	travel := (roadTerrainTravelMinutes(origin.Terrain)+roadTerrainTravelMinutes(destination.Terrain))/2 +
		roadWorldTravelBonus(origin.World)
	speedReduction := realmIndex * 2
	if speedReduction > travel/3 {
		speedReduction = travel / 3
	}
	travel -= speedReduction
	mode := travelModeFor(ridingRealm)
	if mode.Divisor > 1 {
		travel /= mode.Divisor
	}
	// The floor scales with the mode: folding space must not bottom out at the
	// same half hour a mountain footpath does, or the fastest travel in the
	// setting would be indistinguishable from the slowest on a short leg.
	floor := int64(30)
	if mode.Divisor > 1 {
		floor = 30 / mode.Divisor
		if floor < 5 {
			floor = 5
		}
	}
	if travel < floor {
		travel = floor
	}

	danger := (roadTerrainDanger(origin.Terrain)+roadTerrainDanger(destination.Terrain))/2 +
		roadWorldDangerBonus(origin.World)
	danger -= realmIndex / 2
	if origin.SafeZone && destination.SafeZone {
		danger -= 3
	}
	if danger < 5 {
		danger = 5
	}
	danger -= mode.DangerDrop
	if danger > 45 {
		danger = 45
	}
	if danger < 5 {
		danger = 5
	}
	return roadTravelProfile{
		TravelMinutes:   travel,
		DangerScore:     danger,
		EncounterChance: danger,
		Mode:            mode.Name,
		Mount:           mount,
	}
}

type roadRouteLeg struct {
	From    string
	To      string
	Profile roadTravelProfile
	Cost    int64
}

type roadRoutePlan struct {
	Nodes         []string
	Legs          []roadRouteLeg
	TravelMinutes int64
	Cost          int64
	MaxDanger     int64
}

func roadLegCost(profile roadTravelProfile) int64 {
	cost := int64(1) + profile.TravelMinutes/120 + profile.DangerScore/15
	if cost < 1 {
		return 1
	}
	return cost
}

func canonicalRoadRoute(catalog worlddata.Catalog, origin, destination string, realmIndex int64) (roadRoutePlan, bool) {
	return canonicalRoadRouteRiding(catalog, origin, destination, realmIndex, realmIndex, "")
}

// canonicalRoadRouteRiding plans the same route for a traveller who may be
// carrying something that flies. Only the caller that has looked in their bags
// can know that, so it passes the realm they actually cross ground at.
func canonicalRoadRouteRiding(catalog worlddata.Catalog, origin, destination string, realmIndex, ridingRealm int64, mount string) (roadRoutePlan, bool) {
	if origin == destination {
		return roadRoutePlan{}, false
	}
	start, ok := catalog.Locations[origin]
	if !ok {
		return roadRoutePlan{}, false
	}
	target, ok := catalog.Locations[destination]
	if !ok || start.World != target.World {
		return roadRoutePlan{}, false
	}

	const infinity int64 = 1<<62 - 1
	dist := map[string]int64{}
	previous := map[string]string{}
	unvisited := map[string]bool{}
	for name, location := range catalog.Locations {
		if location.Private || location.World != start.World || location.MinRealmIndex > realmIndex {
			continue
		}
		dist[name] = infinity
		unvisited[name] = true
	}
	if !unvisited[origin] || !unvisited[destination] {
		return roadRoutePlan{}, false
	}
	dist[origin] = 0

	for len(unvisited) > 0 {
		current := ""
		best := infinity
		for name := range unvisited {
			if dist[name] < best || (dist[name] == best && (current == "" || name < current)) {
				current = name
				best = dist[name]
			}
		}
		if current == "" || best == infinity {
			break
		}
		delete(unvisited, current)
		if current == destination {
			break
		}
		from := catalog.Locations[current]
		for _, neighbor := range canonicalRoadNeighbors(catalog, current, realmIndex) {
			if !unvisited[neighbor] {
				continue
			}
			profile := canonicalRoadTravelProfileRiding(from, catalog.Locations[neighbor], realmIndex, ridingRealm, mount)
			alt := best + profile.TravelMinutes
			if alt < dist[neighbor] {
				dist[neighbor] = alt
				previous[neighbor] = current
			}
		}
	}
	if dist[destination] == infinity {
		return roadRoutePlan{}, false
	}

	nodes := []string{destination}
	for nodes[len(nodes)-1] != origin {
		prev, exists := previous[nodes[len(nodes)-1]]
		if !exists {
			return roadRoutePlan{}, false
		}
		nodes = append(nodes, prev)
	}
	for left, right := 0, len(nodes)-1; left < right; left, right = left+1, right-1 {
		nodes[left], nodes[right] = nodes[right], nodes[left]
	}

	plan := roadRoutePlan{Nodes: nodes}
	for i := 0; i+1 < len(nodes); i++ {
		from, to := catalog.Locations[nodes[i]], catalog.Locations[nodes[i+1]]
		profile := canonicalRoadTravelProfileRiding(from, to, realmIndex, ridingRealm, mount)
		cost := roadLegCost(profile)
		plan.Legs = append(plan.Legs, roadRouteLeg{From: nodes[i], To: nodes[i+1], Profile: profile, Cost: cost})
		plan.TravelMinutes += profile.TravelMinutes
		plan.Cost += cost
		if profile.DangerScore > plan.MaxDanger {
			plan.MaxDanger = profile.DangerScore
		}
	}
	return plan, len(plan.Legs) > 0
}

func chargeRoadTravelTx(conn *storage.Conn, catalog worlddata.Catalog, userID, cost int64, now float64) error {
	if cost <= 0 {
		return nil
	}
	balance, err := characterWalletBalanceTx(conn, catalog, userID)
	if err != nil {
		return err
	}
	if balance < cost {
		return fmt.Errorf("road travel requires %d spirit stones; only %d available", cost, balance)
	}
	_, err = characterWalletDeltaTx(conn, catalog, userID, -cost, now)
	return err
}

type roadTransitState struct {
	Origin              string   `json:"origin"`
	Destination         string   `json:"destination"`
	Route               []string `json:"route,omitempty"`
	TravelCost          int64    `json:"travel_cost_spirit_stones,omitempty"`
	DepartureGameMinute int64    `json:"departure_game_minute"`
	ArrivalGameMinute   int64    `json:"arrival_game_minute"`
}

func roadTransitStateKey(userID int64) string {
	return fmt.Sprintf("road_transit:%d", userID)
}

// travelStatusQuery reports whether the character is currently mid-transit on
// a road journey, and if so, where to and when they arrive - both as an
// absolute game-clock minute and, when the world clock is actually advancing
// (scale > 0), as a real Unix timestamp the caller can hand straight to a
// Discord <t:...> timestamp for a live, auto-updating countdown. This never
// mutates anything (it is registered as a read-only authoritativeQuery, not a
// mutation) beyond opportunistically clearing an already-arrived transit
// record, exactly like ensureRoadTransitReadyTx does inline for every other
// action - so a stale "still traveling" status is never reported once the
// arrival minute has passed.
func travelStatusQuery(conn *storage.Conn, userID int64) (map[string]any, error) {
	gameMinute, err := readCanonicalWorldGameMinute(conn)
	if err != nil {
		return nil, err
	}
	res, err := conn.Execute(`SELECT value_json FROM world_state WHERE key=?`, []any{roadTransitStateKey(userID)})
	if err != nil {
		return nil, err
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) == 0 {
		return map[string]any{"traveling": false}, nil
	}
	var state roadTransitState
	if err := json.Unmarshal([]byte(fmt.Sprint(res.Rows[0][0])), &state); err != nil {
		// An unreadable journey is no journey (see ensureRoadTransitReadyTx).
		if _, err := conn.Execute(`DELETE FROM world_state WHERE key=?`, []any{roadTransitStateKey(userID)}); err != nil {
			return nil, err
		}
		return map[string]any{"traveling": false}, nil
	}
	if gameMinute >= state.ArrivalGameMinute {
		if _, err := conn.Execute(`DELETE FROM world_state WHERE key=?`, []any{roadTransitStateKey(userID)}); err != nil {
			return nil, err
		}
		return map[string]any{"traveling": false}, nil
	}
	clock, err := readCanonicalWorldClock(conn)
	if err != nil {
		return nil, err
	}
	result := map[string]any{
		"traveling":                 true,
		"origin":                    state.Origin,
		"destination":               state.Destination,
		"route":                     state.Route,
		"travel_cost_spirit_stones": state.TravelCost,
		"departure_game_minute":     state.DepartureGameMinute,
		"arrival_game_minute":       state.ArrivalGameMinute,
		"current_game_minute":       gameMinute,
		"remaining_game_minutes":    state.ArrivalGameMinute - gameMinute,
	}
	if arrivalTS, ok := realTimestampForGameMinute(clock, state.ArrivalGameMinute); ok {
		result["arrival_unix_ts"] = arrivalTS
	}
	if departureTS, ok := realTimestampForGameMinute(clock, state.DepartureGameMinute); ok {
		result["departure_unix_ts"] = departureTS
	}
	return result, nil
}

func ensureRoadTransitReadyTx(conn *storage.Conn, userID, gameMinute int64) error {
	res, err := conn.Execute(`SELECT value_json FROM world_state WHERE key=?`, []any{roadTransitStateKey(userID)})
	if err != nil {
		return err
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) == 0 {
		return nil
	}
	var state roadTransitState
	if err := json.Unmarshal([]byte(fmt.Sprint(res.Rows[0][0])), &state); err != nil {
		// An unreadable journey is no journey. This gate runs before every
		// mutation a player makes, so answering an error here refused all of
		// them for good - the reset that would have cleared the row included,
		// with no way out but a GM's erasure. A lock on state only an action
		// can clear fails towards play (rc.41, rc.56): the row goes and the
		// action proceeds from wherever the character stands.
		_, err := conn.Execute(`DELETE FROM world_state WHERE key=?`, []any{roadTransitStateKey(userID)})
		return err
	}
	if gameMinute >= state.ArrivalGameMinute {
		_, err := conn.Execute(`DELETE FROM world_state WHERE key=?`, []any{roadTransitStateKey(userID)})
		return err
	}
	remaining := state.ArrivalGameMinute - gameMinute
	return fmt.Errorf(
		"road journey to %s is still in progress: arrives at game minute %d (%d game-minutes remaining)",
		state.Destination,
		state.ArrivalGameMinute,
		remaining,
	)
}

func setRoadTransitTx(
	conn *storage.Conn,
	userID int64,
	origin, destination string,
	route []string,
	travelCost, departureGameMinute, arrivalGameMinute int64,
	now float64,
) error {
	if arrivalGameMinute <= departureGameMinute {
		return nil
	}
	state := roadTransitState{
		Origin:              origin,
		Destination:         destination,
		Route:               append([]string(nil), route...),
		TravelCost:          travelCost,
		DepartureGameMinute: departureGameMinute,
		ArrivalGameMinute:   arrivalGameMinute,
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return err
	}
	_, err = conn.Execute(
		`INSERT INTO world_state(key,value_json,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json,updated_at=excluded.updated_at`,
		[]any{roadTransitStateKey(userID), string(encoded), now},
	)
	return err
}

func applyRoadEncounterDamageTx(conn *storage.Conn, userID, requested int64, now float64) (int64, int64, error) {
	if requested <= 0 {
		return 0, 0, nil
	}
	res, err := conn.Execute(`SELECT vitality FROM characters WHERE user_id=?`, []any{userID})
	if err != nil {
		return 0, 0, err
	}
	row := firstRowMap(res)
	if row == nil {
		return 0, 0, errors.New("character not found")
	}
	vitality := storage.ParseInt(row["vitality"])
	damage := requested
	if vitality <= 1 {
		damage = 0
	} else if damage >= vitality {
		damage = vitality - 1
	}
	remaining := vitality - damage
	if damage > 0 {
		if _, err := conn.Execute(`UPDATE characters SET vitality=?,updated_at=? WHERE user_id=?`, []any{remaining, now, userID}); err != nil {
			return 0, 0, err
		}
	}
	return damage, remaining, nil
}

func resolveRoadEncounterTx(conn *storage.Conn, userID int64, profile roadTravelProfile, gameMinute int64, now float64) (map[string]any, int64, error) {
	trigger, err := roadEncounterIntn(100)
	if err != nil {
		return nil, 0, err
	}
	if int64(trigger) >= profile.EncounterChance {
		return nil, 0, nil
	}
	kindRoll, err := roadEncounterIntn(4)
	if err != nil {
		return nil, 0, err
	}
	var kind, detail string
	var delay, requestedDamage int64
	switch kindRoll {
	case 0:
		kind = "blocked_road"
		detail = "A damaged bridge and fallen ward-stones force a careful detour."
		delay = 20 + profile.DangerScore/2
	case 1:
		kind = "qi_weather"
		detail = "A violent qi squall crosses the road and batters exposed travelers."
		delay = 15 + profile.DangerScore/3
		requestedDamage = 1 + profile.DangerScore/12
	case 2:
		kind = "spirit_beast"
		detail = "A territorial spirit beast rushes the roadside before retreating into the wilds."
		delay = 25 + profile.DangerScore/2
		requestedDamage = 1 + profile.DangerScore/10
	default:
		kind = "road_ambush"
		detail = "Road raiders probe the route's defenses before being driven off."
		delay = 20 + profile.DangerScore/2
		requestedDamage = 1 + profile.DangerScore/9
	}
	damage, vitality, err := applyRoadEncounterDamageTx(conn, userID, requestedDamage, now)
	if err != nil {
		return nil, 0, err
	}
	encounter := map[string]any{
		"kind": kind, "detail": detail, "game_minute": gameMinute, "delay_minutes": delay,
		"vitality_damage": damage, "vitality_after": vitality,
	}
	encoded, _ := json.Marshal(encounter)
	if _, err := conn.Execute(
		`INSERT INTO event_log(user_id,event_type,payload_json,created_at) VALUES(?,?,?,?)`,
		[]any{userID, "road_encounter", string(encoded), now},
	); err != nil {
		return nil, 0, err
	}
	return encounter, delay, nil
}

func canonicalRoadNeighbors(catalog worlddata.Catalog, current string, realmIndex int64) []string {
	location, ok := catalog.Locations[current]
	if !ok {
		return nil
	}
	neighbors := make([]string, 0, len(location.Roads))
	seen := map[string]bool{}
	for _, raw := range location.Roads {
		name := strings.TrimSpace(raw)
		if name == "" || seen[name] {
			continue
		}
		destination, exists := catalog.Locations[name]
		if !exists || destination.Private || destination.World != location.World || destination.MinRealmIndex > realmIndex {
			continue
		}
		seen[name] = true
		neighbors = append(neighbors, name)
	}
	sort.Strings(neighbors)
	return neighbors
}

// CityOf is cityOf for the simulation package: which city a place is part of
// (v1.29.0, for the street a crime's chance reads security off).
func CityOf(catalog worlddata.Catalog, location string) string { return cityOf(catalog, location) }

// cityOf resolves a location to the city it belongs to (v0.36.0): a gate,
// a district, a shop or an auction hall answers its city; anywhere else
// answers itself.
func cityOf(catalog worlddata.Catalog, location string) string {
	if loc, ok := catalog.Locations[location]; ok && loc.OutsideLocation != "" && (loc.District != "" || loc.Shop != "" || loc.AuctionHouse != "") {
		return loc.OutsideLocation
	}
	return location
}

// cityPartsOf lists a city's gates and districts, by name, in a fixed order.
func cityPartsOf(catalog worlddata.Catalog, city string) []string {
	parts := []string{}
	for name, loc := range catalog.Locations {
		if loc.District != "" && loc.OutsideLocation == city {
			parts = append(parts, name)
		}
	}
	sort.Strings(parts)
	return parts
}

// cityPartsInPlainSight is what anybody standing in a city, or walking in
// along a road to it, can see of it: its gates and districts less the ones
// that are not in plain sight (a demonic sect's gate, v1.19.0, which only a
// sponsor reveals). knownLocationsTx draws the map from it and the travel
// result names the parts of the city it arrives at from it, so the two cannot
// disagree about what a street shows; cityPartsOf stays for the rules that
// walk the whole city (the envoys' hall, the road-site sweep).
func cityPartsInPlainSight(catalog worlddata.Catalog, city string) []string {
	parts := []string{}
	for _, part := range cityPartsOf(catalog, city) {
		if !catalog.Locations[part].Private {
			parts = append(parts, part)
		}
	}
	return parts
}

// gateFacing is the gate of city that faces neighbour - the one a road
// from neighbour arrives at and the one a road to neighbour leaves by.
func gateFacing(catalog worlddata.Catalog, city, neighbour string) (string, string, bool) {
	loc, ok := catalog.Locations[city]
	if !ok {
		return "", "", false
	}
	for direction, faces := range loc.Gates {
		for _, name := range faces {
			if name != neighbour {
				continue
			}
			for gateName, gate := range catalog.Locations {
				if gate.Gate == direction && gate.OutsideLocation == city {
					return gateName, direction, true
				}
			}
		}
	}
	return "", "", false
}

func knownLocationsTx(conn *storage.Conn, catalog worlddata.Catalog, userID int64, c mechanicsCharacter) (map[string]bool, error) {
	known := map[string]bool{}
	rows, err := conn.Execute(`SELECT location FROM character_location_discoveries WHERE user_id=?`, []any{userID})
	if err != nil {
		return nil, err
	}
	for _, row := range rows.Rows {
		if len(row) > 0 {
			known[fmt.Sprint(row[0])] = true
		}
	}
	// A known part of a city is a known city (v1.19.0). Somebody who has stood
	// at a sect's gate knows which city it is a district of - and a district is
	// walked into only from inside its city, so a gate revealed before the gates
	// were seated (an envoys' hall, a sponsor) would otherwise be known and
	// unreachable. The rule rather than a migration: it is true of every part a
	// discovery row will ever name, and it costs a running world nothing.
	for place := range known {
		if city := cityOf(catalog, place); city != place {
			known[city] = true
		}
	}
	if c.Location != "" && !strings.HasPrefix(c.Location, "abode:") && !strings.HasPrefix(c.Location, "personal_world:") {
		known[c.Location] = true
		for _, neighbor := range canonicalRoadNeighbors(catalog, c.Location, c.accessRealmIndex()) {
			known[neighbor] = true
		}
		// Inside a shop, an auction hall, a gate or a district (v0.35.0,
		// v0.36.0) the city is known, its roads, and every gate and
		// district of it - a city's parts are in plain sight from any of them.
		city := cityOf(catalog, c.Location)
		if city != c.Location {
			known[city] = true
			for _, neighbor := range canonicalRoadNeighbors(catalog, city, c.accessRealmIndex()) {
				known[neighbor] = true
			}
		}
		// A private district (a demonic sect's gate, v1.19.0) is not in plain
		// sight: a sponsor reveals it, as a sponsor always has.
		for _, part := range cityPartsInPlainSight(catalog, city) {
			known[part] = true
		}
		// At a road-side site (v0.39.0) the road runs both ways: both ends
		// of the leg are known, and so is every other site on it.
		if a, b, ok := roadSiteEndpoints(catalog, c.Location); ok {
			known[a], known[b] = true, true
			for _, site := range roadSitesOnLeg(catalog, a, b) {
				known[site] = true
			}
		}
	}
	for name, loc := range catalog.Locations {
		if loc.RealmHub && c.accessRealmIndex() >= worldMinRealm(catalog, loc.World) {
			known[name] = true
		}
	}
	return known, nil
}

var locationDiscoveryIntn = gamerng.Intn
var unexpectedEventIntn = gamerng.Intn

// roadFrontierTx returns every location one road-hop away from anything the
// character already knows (their current spot, prior discoveries, and any
// realm hub they qualify for) - the "edge of the charted map". A location's
// own road neighbors are already auto-known the moment the character stands
// there (see knownLocationsTx), so this frontier is naturally never the
// city's own immediate neighbors while occupying it; it is exactly the
// next ring out, reachable but not yet visited.
func roadFrontierTx(catalog worlddata.Catalog, known map[string]bool, realmIndex int64) map[string]bool {
	frontier := map[string]bool{}
	for name := range known {
		for _, neighbor := range canonicalRoadNeighbors(catalog, name, realmIndex) {
			frontier[neighbor] = true
		}
	}
	return frontier
}

// wildsCandidates is every unknown place in the wilds of a city the
// character knows (v1.7.7): the one way to come upon a place no road reaches
// other than a sect gate's reveal.
func wildsCandidates(catalog worlddata.Catalog, known map[string]bool, world string, realmIndex int64) []string {
	out := []string{}
	for name, loc := range catalog.Locations {
		if loc.WildsOf == "" || known[name] || !known[loc.WildsOf] || loc.World != world || loc.MinRealmIndex > realmIndex || loc.Private {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// discoveryCandidates is every place an explore could turn up for somebody
// who knows `known`: the next ring of the road network, the sites on the
// roads out of a known city, and the wilds of a known city (v1.7.7).
func discoveryCandidates(catalog worlddata.Catalog, known map[string]bool, world string, realmIndex int64) []string {
	// Candidates are restricted to the road frontier of what the character
	// already knows, not "any unknown location anywhere in the world" - a
	// mortal-realm character exploring around their home village should turn
	// up a road to a neighboring city, not a random capital on the far side
	// of the map. Every world's road graph is fully connected from that
	// world's realm-hub city (which every qualifying character always knows,
	// per knownLocationsTx), so this never stalls exploration - it just
	// makes discovery follow the road network outward ring by ring instead
	// of jumping anywhere at once.
	frontier := roadFrontierTx(catalog, known, realmIndex)
	candidates := []string{}
	for name := range frontier {
		loc, ok := catalog.Locations[name]
		if !ok || known[name] || loc.World != world || loc.MinRealmIndex > realmIndex || loc.Private || strings.HasPrefix(name, "abode:") || strings.HasPrefix(name, "personal_world:") {
			continue
		}
		candidates = append(candidates, name)
	}
	// The sites on the roads out of a known city (v0.39.0) are found the
	// same way as the next city along.
	candidates = append(candidates, roadSiteCandidates(catalog, known, world, realmIndex)...)
	// And the wilds of a known city (v1.7.7), which no road reaches.
	candidates = append(candidates, wildsCandidates(catalog, known, world, realmIndex)...)
	return candidates
}

func discoverNextLocationTx(conn *storage.Conn, catalog worlddata.Catalog, userID int64, c mechanicsCharacter, gameMinute int64, now float64) (string, error) {
	known, err := knownLocationsTx(conn, catalog, userID, c)
	if err != nil {
		return "", err
	}
	// A city before a road site or a wild place, and seven finds in ten
	// (v1.15.0): discovery_pace.go is the statement of both.
	candidates := citiesFirst(catalog, discoveryCandidates(catalog, known, currentWorld(c, catalog), c.accessRealmIndex()))
	if len(candidates) == 0 {
		return "", nil
	}
	roll, err := locationDiscoveryIntn(100)
	if err != nil {
		return "", err
	}
	if roll >= discoveryChancePercent {
		return "", nil
	}
	sort.Strings(candidates)
	idx, err := locationDiscoveryIntn(len(candidates))
	if err != nil {
		return "", err
	}
	location := candidates[idx]
	r, err := conn.Execute(`INSERT OR IGNORE INTO character_location_discoveries(user_id,location,discovery_kind,discovered_game_minute,created_at) VALUES(?,?,?,?,?)`, []any{userID, location, "exploration", gameMinute, now})
	if err != nil {
		return "", err
	}
	if r.RowsAffected == 0 {
		return "", nil
	}
	return location, nil
}

func randomExploreReward() (canonicalReward, error) {
	a, err := gamerng.Intn(9)
	if err != nil {
		return canonicalReward{}, err
	}
	b, err := gamerng.Intn(5)
	if err != nil {
		return canonicalReward{}, err
	}
	table := []map[string]int64{{"spirit_herb": 1}, {"spirit_herb": 2}, {"spirit_iron": 1}, {"beast_core": 1}, {}}
	i, err := gamerng.Intn(len(table))
	if err != nil {
		return canonicalReward{}, err
	}
	return canonicalReward{Cultivation: int64(a + 5), SpiritStones: int64(b + 2), Items: table[i]}, nil
}

func eligibleUnexpectedEvents(catalog worlddata.Catalog, c mechanicsCharacter) []worlddata.UnexpectedEvent {
	world := currentWorld(c, catalog)
	out := []worlddata.UnexpectedEvent{}
	for _, e := range catalog.UnexpectedEvents {
		if len(e.Locations) > 0 && !stringInList(e.Locations, c.Location) {
			continue
		}
		if len(e.Worlds) > 0 && !stringInList(e.Worlds, world) {
			continue
		}
		if c.RealmIndex < e.MinRealmIndex {
			continue
		}
		if e.MaxRealmIndex != nil && c.RealmIndex > *e.MaxRealmIndex {
			continue
		}
		if e.Kind == "secret_realm" {
			realm, ok := catalog.SecretRealms[e.SecretRealmID]
			if !ok || realm.Location != c.Location || c.RealmIndex < realm.MinRealmIndex {
				continue
			}
		}
		out = append(out, e)
	}
	return out
}

func unexpectedEventsEnabledTx(conn *storage.Conn) (bool, error) {
	r, err := conn.Execute(`SELECT value_json FROM world_state WHERE key='automation_settings'`, nil)
	if err != nil {
		return false, err
	}
	if len(r.Rows) == 0 {
		return true, nil
	}
	settings, err := decodeJSONMapStrict(fmt.Sprint(r.Rows[0][0]))
	if err != nil {
		return true, nil
	}
	v, ok := settings["unexpected_events"]
	if !ok {
		return true, nil
	}
	if b, ok := v.(bool); ok {
		return b, nil
	}
	return true, nil
}

func rollUnexpectedEvent(catalog worlddata.Catalog, c mechanicsCharacter, enabled bool, chance int) (*worlddata.UnexpectedEvent, error) {
	if !enabled {
		return nil, nil
	}
	events := eligibleUnexpectedEvents(catalog, c)
	if len(events) == 0 {
		return nil, nil
	}
	if chance < 0 {
		chance = 0
	}
	if chance > 100 {
		chance = 100
	}
	n, err := unexpectedEventIntn(100)
	if err != nil {
		return nil, err
	}
	if n >= chance {
		return nil, nil
	}
	total := 0
	for _, e := range events {
		if e.Weight > 0 {
			total += e.Weight
		}
	}
	if total <= 0 {
		return nil, nil
	}
	pick, err := unexpectedEventIntn(total)
	if err != nil {
		return nil, err
	}
	for i := range events {
		w := events[i].Weight
		if w < 0 {
			w = 0
		}
		if pick < w {
			e := events[i]
			return &e, nil
		}
		pick -= w
	}
	return nil, nil
}

func adjustFateTx(conn *storage.Conn, userID, delta, gameMinute int64, reason string, now float64) (int64, int64, error) {
	r, err := conn.Execute(`SELECT points,lifetime_earned,lifetime_spent FROM character_fate WHERE user_id=?`, []any{userID})
	if err != nil {
		return 0, 0, err
	}
	cur, earned, spent := int64(0), int64(0), int64(0)
	if len(r.Rows) > 0 {
		cur = storage.ParseInt(r.Rows[0][0])
		earned = storage.ParseInt(r.Rows[0][1])
		spent = storage.ParseInt(r.Rows[0][2])
	}
	target := cur + delta
	if target < 0 {
		target = 0
	}
	if target > 9 {
		target = 9
	}
	applied := target - cur
	if applied > 0 {
		earned += applied
	} else if applied < 0 {
		spent += -applied
	}
	if _, err = conn.Execute(`INSERT INTO character_fate(user_id,points,lifetime_earned,lifetime_spent,updated_at) VALUES(?,?,?,?,?) ON CONFLICT(user_id) DO UPDATE SET points=excluded.points,lifetime_earned=excluded.lifetime_earned,lifetime_spent=excluded.lifetime_spent,updated_at=excluded.updated_at`, []any{userID, target, earned, spent, now}); err != nil {
		return 0, 0, err
	}
	if applied != 0 {
		if _, err = conn.Execute(`INSERT INTO fate_ledger(user_id,delta,balance_after,reason,game_minute,created_at) VALUES(?,?,?,?,?,?)`, []any{userID, applied, target, reason, gameMinute, now}); err != nil {
			return 0, 0, err
		}
	}
	return target, applied, nil
}

func applyEventParticipationTx(conn *storage.Conn, catalog worlddata.Catalog, userID int64, c mechanicsCharacter, eventID string, reward map[string]any, effect map[string]any, karmaDelta, fateDelta, gameMinute int64, now float64, eventType string) (map[string]any, error) {
	out := map[string]any{}
	rw := rewardFromMap(reward)
	if rw.Cultivation != 0 || rw.SpiritStones != 0 || rw.InsightXP != 0 || len(rw.Items) > 0 {
		awarded, insightGranted, err := applyCanonicalRewardTx(conn, catalog, userID, c, rw, eventType, now)
		if err != nil {
			return nil, err
		}
		out["cultivation_awarded"] = awarded
		out["spirit_stones"] = rw.SpiritStones
		out["insight_xp"] = insightGranted
		out["items"] = rw.Items
		c.Cultivation += awarded
	}
	if len(effect) > 0 {
		key := strings.TrimSpace(fmt.Sprint(effect["effect_key"]))
		if key == "" {
			key = "event_" + eventID
		}
		name := strings.TrimSpace(fmt.Sprint(effect["name"]))
		if name == "" {
			name = titleWords(strings.ReplaceAll(key, "_", " "))
		}
		duration := storage.ParseInt(effect["duration_game_minutes"])
		if duration <= 0 {
			duration = 120
		}
		normalized := map[string]any{}
		for k, v := range effect {
			normalized[k] = v
		}
		normalized["special"] = true
		encoded, _ := json.Marshal(normalized)
		if _, err := conn.Execute(`INSERT INTO active_effects(user_id,effect_key,name,source_type,source_id,effect_json,stacks,starts_game_minute,ends_game_minute,created_at) VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(user_id,effect_key,source_type,source_id) DO UPDATE SET name=excluded.name,effect_json=excluded.effect_json,stacks=excluded.stacks,starts_game_minute=excluded.starts_game_minute,ends_game_minute=excluded.ends_game_minute,created_at=excluded.created_at`, []any{userID, key, name, "random_event", eventID, string(encoded), 1, gameMinute, gameMinute + duration, now}); err != nil {
			return nil, err
		}
		out["effect"] = map[string]any{"effect_key": key, "name": name, "duration_game_minutes": duration}
	}
	if karmaDelta != 0 {
		if _, err := conn.Execute(`UPDATE characters SET karma_score=MAX(-1000,MIN(1000,karma_score+?)),updated_at=? WHERE user_id=?`, []any{karmaDelta, now, userID}); err != nil {
			return nil, err
		}
		r, err := conn.Execute(`SELECT karma_score FROM characters WHERE user_id=?`, []any{userID})
		if err != nil {
			return nil, err
		}
		if len(r.Rows) > 0 {
			out["karma_score"] = storage.ParseInt(r.Rows[0][0])
			out["karma_delta"] = karmaDelta
		}
	}
	if fateDelta != 0 {
		fate, applied, err := adjustFateTx(conn, userID, fateDelta, gameMinute, "event:"+eventID, now)
		if err != nil {
			return nil, err
		}
		out["fate"] = fate
		out["fate_delta"] = applied
	}
	return out, nil
}

func claimActiveEventParticipationTx(conn *storage.Conn, catalog worlddata.Catalog, userID int64, c mechanicsCharacter, gameMinute int64, now float64) ([]map[string]any, error) {
	rows, err := conn.Execute(`SELECT event_key,title,payload_json FROM world_events WHERE active=1 AND ends_at>? AND location=? ORDER BY ends_at`, []any{now, c.Location})
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, row := range rows.Rows {
		if len(row) < 3 {
			continue
		}
		payload, err := decodeJSONMapStrict(fmt.Sprint(row[2]))
		if err != nil {
			continue
		}
		reward, _ := payload["player_reward"].(map[string]any)
		effect, _ := payload["player_effect"].(map[string]any)
		karma := storage.ParseInt(payload["karma_delta"])
		fate := storage.ParseInt(payload["fate_delta"])
		if len(reward) == 0 && len(effect) == 0 && karma == 0 && fate == 0 {
			continue
		}
		ins, err := conn.Execute(`INSERT OR IGNORE INTO event_claims(user_id,event_key,claimed_at) VALUES(?,?,?)`, []any{userID, fmt.Sprint(row[0]), now})
		if err != nil {
			return nil, err
		}
		if ins.RowsAffected == 0 {
			continue
		}
		id := fmt.Sprint(payload["definition_id"])
		if id == "" || id == "<nil>" {
			id = "participation"
		}
		details, err := applyEventParticipationTx(conn, catalog, userID, c, id, reward, effect, karma, fate, gameMinute, now, "world_event_"+id)
		if err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"event_key": fmt.Sprint(row[0]), "title": fmt.Sprint(row[1]), "details": details})
	}
	return out, nil
}

func activateUnexpectedEventTx(conn *storage.Conn, catalog worlddata.Catalog, userID int64, c mechanicsCharacter, event worlddata.UnexpectedEvent, eventKey string, gameMinute int64, now float64) (map[string]any, error) {
	out := map[string]any{"id": event.ID, "title": event.Title, "category": event.Category, "kind": event.Kind, "description": event.Description, "duration_hours": event.DurationHours, "severity": event.Severity, "consequence_text": event.ConsequenceText, "world_effect": event.WorldEffect, "player_reward": event.PlayerReward, "player_effect": event.PlayerEffect, "karma_delta": event.KarmaDelta, "fate_delta": event.FateDelta, "secret_realm_id": event.SecretRealmID}
	switch event.Kind {
	case "personal":
		persistent, err := createPersonalExplorationEventTx(conn, userID, c, event, eventKey, gameMinute, now)
		if err != nil {
			return nil, err
		}
		for key, value := range persistent {
			out[key] = value
		}
		out["activated"] = true
	case "world_event":
		if strings.TrimSpace(eventKey) == "" {
			return nil, errors.New("event_key is required when an unexpected world event is selected")
		}
		ends := now + float64(maxI64(1, event.DurationHours))*3600
		payload := map[string]any{"definition_id": event.ID, "category": event.Category, "severity": event.Severity, "description": event.Description, "consequence_text": event.ConsequenceText, "player_reward": event.PlayerReward, "player_effect": event.PlayerEffect, "karma_delta": event.KarmaDelta, "fate_delta": event.FateDelta, "world_effect": event.WorldEffect}
		enc, _ := json.Marshal(payload)
		_, err := conn.Execute(`UPDATE world_events SET active=0 WHERE active=1 AND ends_at<=?`, []any{now})
		if err != nil {
			return nil, err
		}
		dedupe := "random:" + event.ID
		existing, err := conn.Execute(`SELECT 1 FROM world_events WHERE dedupe_key=? AND location=? AND active=1 AND ends_at>? LIMIT 1`, []any{dedupe, c.Location, now})
		if err != nil {
			return nil, err
		}
		activated := len(existing.Rows) == 0
		if activated {
			_, err = conn.Execute(`INSERT INTO world_events(event_key,dedupe_key,event_type,title,location,payload_json,active,starts_at,ends_at) VALUES(?,?,?,?,?,?,1,?,?) ON CONFLICT(event_key) DO UPDATE SET active=1,dedupe_key=excluded.dedupe_key,payload_json=excluded.payload_json,ends_at=excluded.ends_at`, []any{eventKey, dedupe, "random_event", event.Title, c.Location, string(enc), now, ends})
			if err != nil {
				return nil, err
			}
			impacts, effectErr := applyWorldEventEffectTx(conn, catalog, event.ID, event.Title, c.Location, gameMinute, event.Severity, event.WorldEffect, now)
			if effectErr != nil {
				return nil, effectErr
			}
			out["impacts"] = impacts
			nodes, siteErr := SpawnWorldEventNodes(conn, catalog, eventKey, event.Category, c.Location, event.Severity, now)
			if siteErr != nil {
				return nil, siteErr
			}
			out["site_nodes"] = nodes
			uid := userID
			summary := fmt.Sprintf("A server-wide %s manifested at %s. %s", event.Category, c.Location, event.Description)
			if len(impacts) > 0 {
				summary += " Persistent effects: " + strings.Join(impacts, "; ") + "."
			}
			if histErr := recordWorldHistoryTx(conn, "world_event:"+eventKey+":history", "world_event", event.Title, summary, minI64(95, 50+event.Severity*5), "public", c.Location, "", "world", event.ID, "World phenomenon", "location", c.Location, c.Location, &uid, "", []string{"world event", event.Category, event.ID}, gameMinute, map[string]any{"impacts": impacts, "severity": event.Severity}, now); histErr != nil {
				return nil, histErr
			}
		}
		out["activated"] = activated
		out["event_key"] = eventKey
		out["location"] = c.Location
		out["expires_at"] = ends
	case "secret_realm":
		realm, ok := catalog.SecretRealms[event.SecretRealmID]
		if !ok {
			return nil, errors.New("secret realm definition is missing")
		}
		if strings.TrimSpace(eventKey) == "" {
			return nil, errors.New("event_key is required when a secret realm is selected")
		}
		ends := now + float64(maxI64(1, realm.OpenHours))*3600
		payload := map[string]any{"definition_id": event.ID, "category": event.Category, "realm_id": event.SecretRealmID, "severity": SecretRealmSiteSeverity(realm)}
		enc, _ := json.Marshal(payload)
		_, err := conn.Execute(`UPDATE world_events SET active=0 WHERE active=1 AND ends_at<=?`, []any{now})
		if err != nil {
			return nil, err
		}
		dedupe := "secret_realm:" + event.SecretRealmID
		existing, err := conn.Execute(`SELECT 1 FROM world_events WHERE dedupe_key=? AND location=? AND active=1 AND ends_at>? LIMIT 1`, []any{dedupe, realm.Location, now})
		if err != nil {
			return nil, err
		}
		activated := len(existing.Rows) == 0
		if activated {
			_, err = conn.Execute(`INSERT INTO world_events(event_key,dedupe_key,event_type,title,location,payload_json,active,starts_at,ends_at) VALUES(?,?,?,?,?,?,1,?,?) ON CONFLICT(event_key) DO UPDATE SET active=1,dedupe_key=excluded.dedupe_key,payload_json=excluded.payload_json,ends_at=excluded.ends_at`, []any{eventKey, dedupe, "secret_realm", realm.Name, realm.Location, string(enc), now, ends})
			if err != nil {
				return nil, err
			}
			nodes, siteErr := SpawnSecretRealmSite(conn, catalog, eventKey, event.SecretRealmID, realm.Location, now)
			if siteErr != nil {
				return nil, siteErr
			}
			out["site_nodes"] = nodes
		}
		out["activated"] = activated
		out["event_key"] = eventKey
		out["location"] = realm.Location
		out["expires_at"] = ends
		out["realm_name"] = realm.Name
		out["realm_description"] = realm.Description
		out["open_hours"] = realm.OpenHours
	}
	return out, nil
}

func explorationExploreAction(conn *storage.Conn, catalog worlddata.Catalog, userID int64, raw json.RawMessage) (authoritativeMutation, error) {
	var p explorationPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return authoritativeMutation{}, err
	}
	c, err := loadMechanicsCharacter(conn, catalog, userID)
	if err != nil {
		return authoritativeMutation{}, err
	}
	if c.LifeStatus != "alive" {
		return authoritativeMutation{}, errors.New("only a living incarnation can explore")
	}
	now := float64(time.Now().UnixNano()) / 1e9
	activeEvent, err := activeExplorationEventForUserTx(conn, userID, now)
	if err != nil {
		return authoritativeMutation{}, err
	}
	if activeEvent != nil {
		eventOut, err := explorationEventPublicTx(conn, activeEvent, userID)
		if err != nil {
			return authoritativeMutation{}, err
		}
		result := map[string]any{"kind": "event_active", "event": eventOut, "surprise": eventOut}
		return authoritativeMutation{Result: result, Event: eventledger.Event{Domain: "exploration", EventType: "exploration_event_reopened", EntityType: "exploration_event", EntityID: activeEvent.EventID, SubjectType: "character", SubjectID: fmt.Sprint(userID), GameMinute: p.GameMinute, Payload: result}}, nil
	}
	if strings.HasPrefix(c.Location, "abode:") || strings.HasPrefix(c.Location, "sect_abode:") || strings.HasPrefix(c.Location, "personal_world:") || strings.HasPrefix(c.Location, "birth_family:") {
		return authoritativeMutation{}, errors.New("world exploration is unavailable inside a private residence or personal world")
	}
	loc, ok := catalog.Locations[c.Location]
	if !ok {
		return authoritativeMutation{}, errors.New("current location is not in the world catalog")
	}
	remaining, err := cooldownRemaining(conn, userID, "explore", now)
	if err != nil {
		return authoritativeMutation{}, err
	}
	if remaining > 0 {
		return authoritativeMutation{}, fmt.Errorf("cooldown active: %d seconds", remaining)
	}
	if len(loc.Encounters) == 0 {
		return authoritativeMutation{}, errors.New("current location has no exploration encounters")
	}
	idx, err := gamerng.Intn(len(loc.Encounters))
	if err != nil {
		return authoritativeMutation{}, err
	}
	encounter := loc.Encounters[idx]
	reward, err := randomExploreReward()
	if err != nil {
		return authoritativeMutation{}, err
	}
	// A road-side site (v0.39.0) colours what exploring turns up: a ruin
	// yields twice the things left behind, a shrine steadies the mind.
	switch loc.RoadSite {
	case "ruin":
		for id := range reward.Items {
			reward.Items[id] *= 2
		}
	case "shrine":
		reward.InsightXP += 3
	}
	awarded, insightGranted, err := applyCanonicalRewardTx(conn, catalog, userID, c, reward, "explore_discovery", now)
	if err != nil {
		return authoritativeMutation{}, err
	}
	c.Cultivation += awarded
	shared, err := claimActiveEventParticipationTx(conn, catalog, userID, c, p.GameMinute, now)
	if err != nil {
		return authoritativeMutation{}, err
	}
	discovered, err := discoverNextLocationTx(conn, catalog, userID, c, p.GameMinute, now)
	if err != nil {
		return authoritativeMutation{}, err
	}
	// Walking a city finds its shops (v0.35.0), independently of the road
	// beyond the gate.
	foundShop, err := discoverCityShopTx(conn, catalog, userID, c, p.GameMinute, now)
	if err != nil {
		return authoritativeMutation{}, err
	}
	var discoveredShop any
	if foundShop != "" {
		discoveredShop = shopDiscoveryView(catalog, foundShop)
	}
	// Looking around a place finds whoever went missing within range of it,
	// and the grave of anybody who died there unreached (v1.22.1,
	// explore_search.go).
	foundNPCs, foundGraves, err := searchHereTx(conn, catalog, userID, c.Location, c.accessRealmIndex(), p.GameMinute)
	if err != nil {
		return authoritativeMutation{}, err
	}
	enabled, err := unexpectedEventsEnabledTx(conn)
	if err != nil {
		return authoritativeMutation{}, err
	}
	surprise, err := rollUnexpectedEvent(catalog, c, enabled, unexpectedEventChanceFromEnv())
	if err != nil {
		return authoritativeMutation{}, err
	}
	var surpriseOut map[string]any
	if surprise != nil {
		surpriseOut, err = activateUnexpectedEventTx(conn, catalog, userID, c, *surprise, p.EventKey, p.GameMinute, now)
		if err != nil {
			return authoritativeMutation{}, err
		}
	}
	if err = setCooldown(conn, userID, "explore", cooldownSecondsFor(cooldownExplore), now); err != nil {
		return authoritativeMutation{}, err
	}
	kind := "exploration"
	if surpriseOut != nil {
		kind = "event_started"
	}
	var discoveredSite any
	if discovered != "" && catalog.Locations[discovered].RoadSite != "" {
		discoveredSite = roadSiteView(catalog, discovered)
	}
	result := map[string]any{"kind": kind, "location": c.Location, "encounter": encounter, "cultivation_awarded": awarded, "spirit_stones": reward.SpiritStones, "items": reward.Items, "insight_xp": insightGranted, "shared_claims": shared, "discovered_location": discovered, "discovered_site": discoveredSite, "discovered_shop": discoveredShop, "site_kind": loc.RoadSite, "surprise": surpriseOut, "event": surpriseOut, "found_npcs": foundNPCs, "found_graves": foundGraves}
	return authoritativeMutation{Result: result, Event: eventledger.Event{Domain: "exploration", EventType: "exploration_resolved", EntityType: "character", EntityID: fmt.Sprint(userID), GameMinute: p.GameMinute, Payload: result}}, nil
}

// travelPlanned is a journey decided and not taken: every refusal
// exploration.travel makes before it charges anything, and the road it would
// walk. planTravelTx is the one statement of both (v1.26.0), so the preview a
// player is shown before they leave (exploration.travel_preview) and the
// journey itself cannot disagree about whether they may go, by which road, or
// what it costs.
type travelPlanned struct {
	c          mechanicsCharacter
	dest, cur  worlddata.LocationDefinition
	originCity string
	mode       string
	plan       roadRoutePlan
	found      bool
	siteHop    bool
	modeName   string
}

func planTravelTx(conn *storage.Conn, catalog worlddata.Catalog, userID int64, destination, modeIn string) (travelPlanned, error) {
	destination = strings.TrimSpace(destination)
	if destination == "" {
		return travelPlanned{}, errors.New("destination is required")
	}
	c, err := loadMechanicsCharacter(conn, catalog, userID)
	if err != nil {
		return travelPlanned{}, err
	}
	if c.LifeStatus != "alive" {
		return travelPlanned{}, errors.New("only a living incarnation can travel")
	}
	now := float64(time.Now().UnixNano()) / 1e9
	if active, err := activeExplorationEventForUserTx(conn, userID, now); err != nil {
		return travelPlanned{}, err
	} else if active != nil {
		return travelPlanned{}, fmt.Errorf("resolve or leave active exploration event %s before travelling", active.EventID)
	}
	if strings.HasPrefix(c.Location, "abode:") {
		return travelPlanned{}, errors.New("leave the player-owned property before normal travel")
	}
	if strings.HasPrefix(c.Location, "personal_world:") {
		return travelPlanned{}, errors.New("leave the personal world before normal travel")
	}
	if strings.HasPrefix(c.Location, "sect_abode:") {
		return travelPlanned{}, errors.New("leave the sect abode before normal travel")
	}
	if strings.HasPrefix(c.Location, "birth_family:") {
		return travelPlanned{}, errors.New("leave the birth family household before normal travel")
	}
	dest, ok := catalog.Locations[destination]
	if !ok {
		return travelPlanned{}, errors.New("unknown destination")
	}
	if c.Location == destination {
		return travelPlanned{}, errors.New("already at destination")
	}
	if dest.AuctionHouse != "" {
		return travelPlanned{}, errors.New("auction houses must be entered through their warded doors")
	}
	if cur, ok := catalog.Locations[c.Location]; ok && cur.AuctionHouse != "" {
		outside := cur.OutsideLocation
		if outside == "" {
			outside = "Greenriver Town"
		}
		if destination != outside {
			return travelPlanned{}, fmt.Errorf("warded auction exit leads first to %s", outside)
		}
	}
	// A shop (v0.35.0) is entered from anywhere in its city - the street, a
	// gate, a district, another shop - and its door opens back onto the
	// street. A gate or district (v0.36.0) is walked to from anywhere in
	// its city except through a shop door. An auction hall keeps its own
	// warded door, above.
	cur := catalog.Locations[c.Location]
	originCity := cityOf(catalog, c.Location)
	// A waystation's stall (v0.39.0) is the waystation itself: no door,
	// so the shop rules below do not apply to a road-side site.
	if dest.Shop != "" && dest.RoadSite == "" {
		if originCity != dest.OutsideLocation {
			return travelPlanned{}, fmt.Errorf("%s is in %s; travel there first", destination, dest.OutsideLocation)
		}
	} else if cur.Shop != "" && cur.RoadSite == "" && destination != cur.OutsideLocation {
		return travelPlanned{}, fmt.Errorf("the shop door opens onto %s", cur.OutsideLocation)
	} else if dest.District != "" && originCity != dest.OutsideLocation {
		return travelPlanned{}, fmt.Errorf("%s is in %s; travel there first", destination, dest.OutsideLocation)
	}
	if c.accessRealmIndex() < dest.MinRealmIndex {
		return travelPlanned{}, errors.New("destination lies beyond the character's current cultivation")
	}

	mode := strings.TrimSpace(strings.ToLower(modeIn))
	if mode == "" {
		mode = "known"
	}
	if mode == "hub" {
		if !dest.RealmHub {
			return travelPlanned{}, errors.New("destination is not a realm capital")
		}
		if c.accessRealmIndex() < worldMinRealm(catalog, dest.World) {
			return travelPlanned{}, errors.New("realm capital is not yet unlocked")
		}
	} else {
		known, err := knownLocationsTx(conn, catalog, userID, c)
		if err != nil {
			return travelPlanned{}, err
		}
		if !known[destination] {
			return travelPlanned{}, errors.New("destination route has not been discovered")
		}
	}
	out := travelPlanned{c: c, dest: dest, cur: cur, originCity: originCity, mode: mode, modeName: travelModeFor(c.accessRealmIndex()).Name}

	// A road-side site (v0.39.0) is half a leg from either end of its road
	// and from the other sites on it; from a site the road leads nowhere
	// else. A site is never a hub.
	out.siteHop = dest.RoadSite != "" || cur.RoadSite != ""
	if out.siteHop && mode == "hub" {
		return travelPlanned{}, errors.New("a road-side site is reached by its road, not by the realm gate")
	}
	if mode != "hub" {
		if out.siteHop {
			out.plan, out.found = roadSiteHop(catalog, originCity, destination, c.accessRealmIndex())
			if !out.found {
				if cur.RoadSite != "" {
					a, b, _ := roadSiteEndpoints(catalog, c.Location)
					return travelPlanned{}, fmt.Errorf("the road from %s leads back to %s or on to %s", c.Location, a, b)
				}
				return travelPlanned{}, fmt.Errorf("%s lies on the road between %s and %s; travel to either first", destination, dest.RoadLeg[0], dest.RoadLeg[1])
			}
		} else {
			// What is in their bags decides how they cross the ground.
			flight, mount, ferr := bestFlightArtifact(conn, catalog, userID)
			if ferr != nil {
				return travelPlanned{}, ferr
			}
			riding := c.accessRealmIndex()
			if flight > riding {
				riding = flight
			} else {
				mount = ""
			}
			out.plan, out.found = canonicalRoadRouteRiding(catalog, originCity, destination, c.accessRealmIndex(), riding, mount)
		}
	}
	return out, nil
}

func explorationTravelAction(conn *storage.Conn, catalog worlddata.Catalog, userID int64, raw json.RawMessage) (authoritativeMutation, error) {
	var p travelPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return authoritativeMutation{}, err
	}
	p.Destination = strings.TrimSpace(p.Destination)
	if p.Destination == "" {
		return authoritativeMutation{}, errors.New("destination is required")
	}
	t, err := planTravelTx(conn, catalog, userID, p.Destination, p.Mode)
	if err != nil {
		return authoritativeMutation{}, err
	}
	c, dest, originCity, mode := t.c, t.dest, t.originCity, t.mode
	now := float64(time.Now().UnixNano()) / 1e9

	route := []string{}
	roadLegs := []map[string]any{}
	roadEncounters := []map[string]any{}
	travelMinutes := int64(0)
	travelCost := int64(0)
	dangerScore := int64(0)
	encounterChance := int64(0)
	roadConnection := false
	// How they crossed it, and what carried them if anything did. Read off
	// the plan rather than recomputed, so the words can never disagree with
	// the minutes they were charged.
	travelModeName, travelMount := t.modeName, ""
	travelCurrency := ""
	siteHop := t.siteHop
	if mode != "hub" {
		plan, found := t.plan, t.found
		if found {
			roadConnection = true
			route = plan.Nodes
			travelCost = plan.Cost
			dangerScore = plan.MaxDanger
			if len(plan.Legs) > 0 {
				travelModeName = plan.Legs[0].Profile.Mode
				travelMount = plan.Legs[0].Profile.Mount
			}
			// The coin it is paid in, named for the reply (v1.26.0): the toll
			// used to leave the purse without a word.
			if code, cerr := characterBaseCurrencyTx(conn, catalog, userID); cerr == nil {
				travelCurrency = firstNonempty(catalog.Currencies[code].Name, code)
			}
			if err := chargeRoadTravelTx(conn, catalog, userID, travelCost, now); err != nil {
				return authoritativeMutation{}, err
			}
			elapsed := int64(0)
			for _, leg := range plan.Legs {
				encounterChance = maxI64(encounterChance, leg.Profile.EncounterChance)
				elapsed += leg.Profile.TravelMinutes
				encounter, delay, err := resolveRoadEncounterTx(conn, userID, leg.Profile, p.GameMinute+elapsed, now)
				if err != nil {
					return authoritativeMutation{}, err
				}
				elapsed += delay
				travelMinutes = elapsed
				legOut := map[string]any{
					"from":                     leg.From,
					"to":                       leg.To,
					"base_travel_minutes":      leg.Profile.TravelMinutes,
					"danger":                   leg.Profile.DangerScore,
					"encounter_chance_percent": leg.Profile.EncounterChance,
					"cost_spirit_stones":       leg.Cost,
				}
				if encounter != nil {
					legOut["encounter"] = encounter
					roadEncounters = append(roadEncounters, encounter)
				}
				roadLegs = append(roadLegs, legOut)
			}
		}
	}

	// Arrival by road is at the gate facing the road you came by (v0.36.0);
	// departure by road is by the gate facing the first leg. A city with no
	// gates, or a direct journey, lands on the destination itself.
	arrivedAt, arrivalGate, leftBy := p.Destination, "", ""
	if roadConnection {
		arrivedAt, arrivalGate, leftBy = travelEnds(catalog, p.Destination, originCity, route)
	}
	if _, err = moveCharacterTx(conn, catalog, userID, arrivedAt, now); err != nil {
		return authoritativeMutation{}, err
	}

	discoveryKind := "travel"
	if roadConnection {
		discoveryKind = "road_travel"
		for _, location := range route[1:] {
			if _, err = conn.Execute(
				`INSERT OR IGNORE INTO character_location_discoveries(user_id,location,discovery_kind,discovered_game_minute,created_at) VALUES(?,?,?,?,?)`,
				[]any{userID, location, discoveryKind, p.GameMinute, now},
			); err != nil {
				return authoritativeMutation{}, err
			}
		}
	} else if _, err = conn.Execute(
		`INSERT OR IGNORE INTO character_location_discoveries(user_id,location,discovery_kind,discovered_game_minute,created_at) VALUES(?,?,?,?,?)`,
		[]any{userID, p.Destination, discoveryKind, p.GameMinute, now},
	); err != nil {
		return authoritativeMutation{}, err
	}

	// The road's length is what the toll and the harness read; the wait is
	// the share of it TRAVEL_TIME_PERCENT keeps (v1.2.0, travel_pace.go), and
	// only the wait puts a traveller in transit.
	waitMinutes := int64(0)
	if roadConnection {
		waitMinutes = scaledTravelWait(conn, travelMinutes)
	}
	arrivalGameMinute := p.GameMinute + waitMinutes
	if roadConnection && waitMinutes > 0 {
		if err := setRoadTransitTx(
			conn,
			userID,
			originCity,
			p.Destination,
			route,
			travelCost,
			p.GameMinute,
			arrivalGameMinute,
			now,
		); err != nil {
			return authoritativeMutation{}, err
		}
	}

	var roadEncounterOut any
	if len(roadEncounters) > 0 {
		roadEncounterOut = roadEncounters[0]
	}
	// The sites by the road (v0.39.0): whoever walks a leg finds what
	// stands on it, and one time in two what lies off it.
	sitesFound := []map[string]any{}
	if roadConnection {
		sitesFound, err = discoverRoadSitesTx(conn, catalog, userID, route, p.GameMinute, now)
		if err != nil {
			return authoritativeMutation{}, err
		}
	}
	result := map[string]any{
		"from":                          c.Location,
		"destination":                   p.Destination,
		"world":                         dest.World,
		"description":                   dest.Description,
		"safe_zone":                     dest.SafeZone,
		"realm_hub":                     dest.RealmHub,
		"road_connection":               roadConnection,
		"road_route":                    route,
		"road_legs":                     roadLegs,
		"road_hops":                     len(roadLegs),
		"departure_game_minute":         p.GameMinute,
		"arrival_game_minute":           arrivalGameMinute,
		"travel_minutes":                travelMinutes,
		"wait_minutes":                  waitMinutes,
		"travel_mode":                   travelModeName,
		"travel_mount":                  travelMount,
		"travel_cost_spirit_stones":     travelCost,
		"travel_cost_currency":          travelCurrency,
		"road_danger":                   dangerScore,
		"road_encounter_chance_percent": encounterChance,
		"road_encounter":                roadEncounterOut,
		"road_encounters":               roadEncounters,
		"traveling":                     roadConnection && waitMinutes > 0,
		"arrived_at":                    arrivedAt,
		"arrival_gate":                  arrivalGate,
		"left_by_gate":                  leftBy,
		"city_parts":                    cityPartsInPlainSight(catalog, p.Destination),
		"road_sites_found":              sitesFound,
		"site_kind":                     dest.RoadSite,
		"site_leg":                      append([]string{}, dest.RoadLeg...),
	}
	// Merchants on the way (v0.34.1): whoever walks a leg of this route or
	// waits in a city it passes is named, so the traveller knows to stop.
	// A hop to a site is on the leg the site lies on (v0.39.0).
	if roadConnection {
		merchantRoute := route
		if siteHop {
			site := p.Destination
			if dest.RoadSite == "" {
				site = c.Location
			}
			if a, b, ok := roadSiteEndpoints(catalog, site); ok {
				merchantRoute = []string{a, b}
			}
		}
		encounters, err := merchantEncountersOnRoute(conn, catalog, merchantRoute, p.GameMinute)
		if err != nil {
			return authoritativeMutation{}, err
		}
		result["merchant_encounters"] = encounters
	}
	// Best-effort: hand back real Unix timestamps for departure/arrival too,
	// so the reply can show a live Discord countdown instead of a bare
	// game-minute figure. Not fatal if the world clock can't be read - the
	// game-minute fields above are always present regardless.
	if clock, clockErr := readCanonicalWorldClock(conn); clockErr == nil {
		if ts, ok := realTimestampForGameMinute(clock, p.GameMinute); ok {
			result["departure_unix_ts"] = ts
		}
		if ts, ok := realTimestampForGameMinute(clock, arrivalGameMinute); ok {
			result["arrival_unix_ts"] = ts
		}
	}
	return authoritativeMutation{
		Result: result,
		Event: eventledger.Event{
			Domain:     "exploration",
			EventType:  "travel_completed",
			EntityType: "character",
			EntityID:   fmt.Sprint(userID),
			GameMinute: p.GameMinute,
			Payload:    result,
		},
	}, nil
}

type huntBeast struct {
	Name         string
	TN           int64
	TamingTN     int64
	Rank         int64
	Element      string
	Temperament  string
	Bloodline    string
	Intelligence int64
	Loot         map[string]int64
	Stones       int64
	Cultivation  int64
}

func randomHuntBeast(realmIndex int64) (huntBeast, error) {
	base := []huntBeast{{Name: "Iron-Horn Boar", TN: 12, Loot: map[string]int64{"beast_core": 1, "spirit_iron": 1}, Element: "Earth", Temperament: "stubborn", Bloodline: "Ironhide", Intelligence: 11}, {Name: "Mistclaw Wolf", TN: 13, Loot: map[string]int64{"beast_core": 1}, Element: "Wind", Temperament: "cautious", Bloodline: "Mistclaw", Intelligence: 16}, {Name: "Riverfang Serpent", TN: 14, Loot: map[string]int64{"beast_core": 1, "spirit_herb": 1}, Element: "Water", Temperament: "calculating", Bloodline: "Riverfang", Intelligence: 18}, {Name: "Stoneback Ape", TN: 15, Loot: map[string]int64{"beast_core": 2}, Element: "Earth", Temperament: "proud", Bloodline: "Stoneback", Intelligence: 20}}
	i, err := gamerng.Intn(len(base))
	if err != nil {
		return huntBeast{}, err
	}
	b := base[i]
	scaled := realmIndex
	if scaled < 0 {
		scaled = 0
	}
	if scaled > 12 {
		scaled = 12
	}
	add := scaled
	if add > 4 {
		add = 4
	}
	b.TN += add
	tameAdd := scaled
	if tameAdd > 5 {
		tameAdd = 5
	}
	b.TamingTN = b.TN - add + 2 + tameAdd
	b.Rank = scaled / 4
	b.Intelligence += scaled
	if b.Intelligence > 60 {
		b.Intelligence = 60
	}
	s, err := gamerng.Intn(7)
	if err != nil {
		return huntBeast{}, err
	}
	g, err := gamerng.Intn(10)
	if err != nil {
		return huntBeast{}, err
	}
	b.Stones = int64(4 + s)
	b.Cultivation = int64(8 + g)
	return b, nil
}

// HuntQuarry is one animal off the roster /hunt draws on, in the shape the
// world tick needs (v1.0.0-rc.22). The world's own hunters go after the same
// beasts a player does - a second roster kept in the simulation package would
// be a second set of animals, and the point is that these are the same woods.
type HuntQuarry struct {
	Name        string
	TN          int64
	Rank        int64
	Loot        map[string]int64
	Stones      int64
	Cultivation int64
}

// RollHuntQuarry draws one beast scaled to the hunter's realm.
func RollHuntQuarry(realmIndex int64) (HuntQuarry, error) {
	b, err := randomHuntBeast(realmIndex)
	if err != nil {
		return HuntQuarry{}, err
	}
	loot := make(map[string]int64, len(b.Loot))
	for id, qty := range b.Loot {
		loot[id] = qty
	}
	return HuntQuarry{Name: b.Name, TN: b.TN, Rank: b.Rank, Loot: loot, Stones: b.Stones, Cultivation: b.Cultivation}, nil
}

// huntCompanionBonusTx is combatCompanionBonus for a hunt, and 0 when the
// tables a fixture or a fresh world lacks are not there - a hunt must not
// refuse over a companion it does not have.
func huntCompanionBonusTx(conn *storage.Conn, userID int64) int64 {
	if !tableExistsTx(conn, "spirit_beasts") || !tableExistsTx(conn, "artifact_bonds") {
		return 0
	}
	bonus, err := combatCompanionBonus(conn, userID)
	if err != nil {
		return 0
	}
	return bonus
}

func explorationHuntAction(conn *storage.Conn, catalog worlddata.Catalog, userID int64, raw json.RawMessage) (authoritativeMutation, error) {
	var p huntPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return authoritativeMutation{}, err
	}
	c, err := loadMechanicsCharacter(conn, catalog, userID)
	if err != nil {
		return authoritativeMutation{}, err
	}
	if c.LifeStatus != "alive" {
		return authoritativeMutation{}, errors.New("only a living incarnation can hunt")
	}
	if strings.HasPrefix(c.Location, "abode:") || strings.HasPrefix(c.Location, "sect_abode:") || strings.HasPrefix(c.Location, "personal_world:") || strings.HasPrefix(c.Location, "birth_family:") {
		return authoritativeMutation{}, errors.New("hunting is unavailable inside a private residence or personal world")
	}
	now := float64(time.Now().UnixNano()) / 1e9
	if active, err := activeExplorationEventForUserTx(conn, userID, now); err != nil {
		return authoritativeMutation{}, err
	} else if active != nil {
		return authoritativeMutation{}, fmt.Errorf("resolve or leave active exploration event %s before hunting", active.EventID)
	}
	remaining, err := cooldownRemaining(conn, userID, "hunt", now)
	if err != nil {
		return authoritativeMutation{}, err
	}
	if remaining > 0 {
		return authoritativeMutation{}, fmt.Errorf("cooldown active: %d seconds", remaining)
	}
	// A shrine (v0.39.0) is no hunting ground; a hunting ground is the
	// best one there is - the beasts are there to be found, so the roll is
	// easier and the spoils richer.
	siteKind := catalog.Locations[c.Location].RoadSite
	if siteKind == "shrine" {
		return authoritativeMutation{}, errors.New("no beast is hunted on a shrine's ground")
	}
	siteBonus := int64(0)
	if siteKind == "hunting_ground" {
		siteBonus = huntingGroundRollBonus
	}
	beast, err := randomHuntBeast(c.RealmIndex)
	if err != nil {
		return authoritativeMutation{}, err
	}
	if siteBonus > 0 {
		beast.Stones += beast.Stones / 2
		beast.Cultivation += beast.Cultivation / 2
	}
	agility, err := canonicalAttribute(conn, catalog, userID, p.GameMinute, "agility")
	if err != nil {
		return authoritativeMutation{}, err
	}
	body, err := canonicalAttribute(conn, catalog, userID, p.GameMinute, "body")
	if err != nil {
		return authoritativeMutation{}, err
	}
	dual := int64(0)
	if c.RealmIndex == c.BodyRealmIndex && c.Phase == c.BodyPhase {
		dual = 1
	}
	// What a fight is fought with, a hunt is too (v1.28.0): an effect that
	// steadies a cultivator in battle - the Thousand Beast Valley's hunting
	// musk carries `combat_bonus` and says beasts misjudge its wearer - and a
	// companion beast at their side. Both were read by a battle and by no
	// hunt, though the hunt is the fight most cultivators have every day.
	huntEdge, err := canonicalAdditiveEffectBonus(conn, catalog, userID, c.Location, p.GameMinute, "combat_bonus")
	if err != nil {
		return authoritativeMutation{}, err
	}
	companion := huntCompanionBonusTx(conn, userID)
	roll, err := rollCheck(agility+body+1+dual+siteBonus+huntEdge+companion, beast.TN)
	if err != nil {
		return authoritativeMutation{}, err
	}
	if err = setCooldown(conn, userID, "hunt", cooldownSecondsFor(cooldownHunt), now); err != nil {
		return authoritativeMutation{}, err
	}
	awarded := int64(0)
	var bonded map[string]any
	var wild map[string]any
	bodyTempered := int64(0)
	if roll["success"].(bool) {
		awarded, _, err = applyCanonicalRewardTx(conn, catalog, userID, c, canonicalReward{Cultivation: beast.Cultivation, SpiritStones: beast.Stones, Items: beast.Loot}, "hunt_success", now)
		if err != nil {
			return authoritativeMutation{}, err
		}
		// A hunt tempers the body that made it (v1.20.0).
		if bodyTempered, err = temperBodyByUseTx(conn, catalog, userID, "hunt", now); err != nil {
			return authoritativeMutation{}, err
		}
		margin := storage.ParseInt(roll["margin"])
		rows, err := conn.Execute(`SELECT beast_id,name,species,active FROM spirit_beasts WHERE user_id=? ORDER BY active DESC,loyalty DESC,beast_id`, []any{userID})
		if err != nil {
			return authoritativeMutation{}, err
		}
		speciesExists := false
		for _, r := range rows.Rows {
			if len(r) > 2 && fmt.Sprint(r[2]) == beast.Name {
				speciesExists = true
			}
		}
		can := len(rows.Rows) < 5 && !speciesExists
		if can && c.Path == "Beast Binder" && margin >= 8 {
			if len(rows.Rows) > 0 {
				if _, err = conn.Execute(`UPDATE spirit_beasts SET active=0 WHERE user_id=?`, []any{userID}); err != nil {
					return authoritativeMutation{}, err
				}
			}
			r, err := conn.Execute(`INSERT INTO spirit_beasts(user_id,name,species,rank,element,intelligence,temperament,bloodline,evolution_stage,loyalty,contract_type,active,techniques_json,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,0,25,'equality',?,'[]',?,?)`, []any{userID, beast.Name, beast.Name, beast.Rank, beast.Element, beast.Intelligence, "respectful", beast.Bloodline, len(rows.Rows) == 0, now, now})
			if err != nil {
				return authoritativeMutation{}, err
			}
			bonded = map[string]any{"beast_id": r.LastInsertID, "name": beast.Name, "species": beast.Name, "rank": beast.Rank, "element": beast.Element, "intelligence": beast.Intelligence, "temperament": "respectful", "bloodline": beast.Bloodline, "loyalty": 25, "contract_type": "equality", "active": len(rows.Rows) == 0}
		} else {
			threshold := int64(4)
			if c.Path == "Beast Binder" {
				threshold = 2
			}
			// A Beast Tide brings them down the passes (v1.0.7). The rate was
			// authored on the era whose entire identity is beasts and was read
			// by nothing, so a Beast Tide did nothing whatever to beasts - it
			// was mechanically "caravans are fifteen percent riskier".
			//
			// It divides the margin a hunt must clear rather than multiplying a
			// chance, because this is a 2d10 margin and not a percentage; a rate
			// above 1 makes the encounter easier to reach, below 1 harder.
			// Floored at 1, so no era can make an encounter automatic.
			if rate := EraModifier(conn, EraWorldOf(catalog, c.Location), "beast_encounter_rate", 1); rate > 0 && rate != 1 {
				threshold = maxI64(1, int64(math.Round(float64(threshold)/rate)))
			}
			if can && margin >= threshold {
				taming := beast.TamingTN
				if c.Path == "Beast Binder" && taming > 7 {
					taming -= 2
					if taming < 7 {
						taming = 7
					}
				}
				expires := p.GameMinute + 180
				r, err := conn.Execute(`INSERT INTO wild_beast_encounters(user_id,species,rank,element,intelligence,temperament,bloodline,taming_tn,location,expires_game_minute,status,created_game_minute,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,'available',?,?,?)`, []any{userID, beast.Name, beast.Rank, beast.Element, beast.Intelligence, beast.Temperament, beast.Bloodline, taming, c.Location, expires, p.GameMinute, now, now})
				if err != nil {
					return authoritativeMutation{}, err
				}
				wild = map[string]any{"encounter_id": r.LastInsertID, "species": beast.Name, "rank": beast.Rank, "element": beast.Element, "intelligence": beast.Intelligence, "temperament": beast.Temperament, "bloodline": beast.Bloodline, "taming_tn": taming, "location": c.Location, "expires_game_minute": expires}
			}
		}
	}
	beastOut := map[string]any{"name": beast.Name, "tn": beast.TN, "taming_tn": beast.TamingTN, "rank": beast.Rank, "element": beast.Element, "temperament": beast.Temperament, "bloodline": beast.Bloodline, "intelligence": beast.Intelligence, "loot": beast.Loot, "stones": beast.Stones, "cultivation": beast.Cultivation}
	result := map[string]any{"beast": beastOut, "roll": roll, "success": roll["success"], "cultivation_awarded": awarded, "bonded_beast": bonded, "wild_encounter": wild, "site_kind": siteKind, "site_bonus": siteBonus, "hunt_edge": huntEdge, "companion_bonus": companion, "body_tempered": bodyTempered}
	return authoritativeMutation{Result: result, Event: eventledger.Event{Domain: "exploration", EventType: "hunt_resolved", EntityType: "character", EntityID: fmt.Sprint(userID), GameMinute: p.GameMinute, Payload: result}}, nil
}

package stationlog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"shingo/protocol"
	"shingocore/store/internal/helpers"
)

// cutover.go: the count from the log. A station's cutover row is where its
// count moves from the old stream's deltas to its log. Its apply adds what
// the old stream carried that Core had not applied (carry) and declares each
// of the station's carts at its count (declareCarts); each draw above it then
// moves its cart's count by its verdict's parts, once (countDraws). A station
// with no cutover row counts from its log start: one born on the log, and a
// box started fresh under a station's uid (CountsFromLogAt).

// KindCutover is the row an Edge should write once, at the head of its log,
// where its count moves from the old stream to the log; its body names each
// bin scope the old stream held (cutoverBody).
const KindCutover = "cutover"

// Carry is one bin scope a cutover row carries: the bin, the delta epoch
// (the bin's generation) the Edge's deltas for it named, the scope's last
// seq, and its running net, every part the Edge flushed for the bin in that
// epoch.
type Carry struct {
	Bin   int64 `json:"bin"`
	Epoch int64 `json:"epoch"`
	Seq   int64 `json:"seq"`
	Net   int64 `json:"net"`
}

// cutoverBody is a cutover row's body: {"carried":[{bin,epoch,seq,net}]}.
type cutoverBody struct {
	Carried []Carry `json:"carried"`
}

// Carried is a carry as the apply took it: Add, the parts it added (the net
// less what Core applied of the scope), or Listed, why it added none and the
// cart wants a person's look.
type Carried struct {
	Carry
	Add    int64
	Listed string
}

// Cutover is the cutover row an apply took: its row, each carry as taken,
// in bin order (none where its body does not read: it is set aside), and the
// carts it declared, in id order.
type Cutover struct {
	Era      int64
	ID       int64
	Carried  []Carried
	Declared []int64
}

// Counted is a change the apply made to a cart's count: the cart, its
// payload, the parts (signed as the count moves) and its count after, and the
// row it was made for: a draw's, a person's count's (declarePersons), or the
// cutover row's for a carry. Cleared: the change's effects cleared the cart
// (Effects), so its count after is 0 and the bins feed should be told after
// the commit.
type Counted struct {
	Cart    int64
	Payload string
	Parts   int64
	Count   int64
	Era     int64
	ID      int64
	Cleared bool
}

// verdictKey is a verdict's row in its station's log.
type verdictKey struct{ era, id int64 }

// cutoverAt is where station's count from its log starts: its lowest cutover
// row of a live era that counts (CountsSQL, which keeps a closed era's rows
// at or above its close), found false for none. A cutover row an Edge
// restored from a backup writes again, in the close's next era, is then just
// a row: its stale carry moves no count. One statement, on
// idx_station_log_cutover, whose predicate it names as text: with the kind a
// parameter a plan made for any value cannot use it.
// PIN: TestApplyPage_APageReadsItsOwnRowsNotItsStations
// PIN: TestCutover_ACutoverRowFromAPiRestoredBeforeItsUpgradeChangesNoCount
func cutoverAt(tx *sql.Tx, station string) (verdictKey, bool, error) {
	var at verdictKey
	err := tx.QueryRow(`SELECT s.era, s.id FROM station_log s
		WHERE s.station_uid = $1 AND s.kind = '`+KindCutover+`' AND s.era > 0 AND `+CountsSQL("s")+`
		ORDER BY s.era, s.id LIMIT 1`, station).Scan(&at.era, &at.id)
	if errors.Is(err, sql.ErrNoRows) {
		return verdictKey{}, false, nil
	}
	if err != nil {
		return verdictKey{}, false, fmt.Errorf("read station %s's cutover row: %w", station, err)
	}
	return at, true, nil
}

// CountsFromLogAt reports whether Core counts station from its log at row
// (era, id): its cutover row (cutoverAt) lies below the row, or it has none,
// whatever stream its uid ran on before (a box started fresh under a
// station's uid holds no bin scope, so it writes none). With no cutover row
// held, a row Core does not hold yet counts only for a station that never
// sent a bin delta: an upgraded Edge's cutover row may still be coming below
// it, and its carry would add again what a count at the row holds. countDraws
// counts by the same rule: a draw is a row Core holds, and every row below it is
// held or never comes (judge). One statement, two with no cutover row.
// PIN: TestCount_AReplacedBoxCountsFromItsLogStart
// PIN: TestConfirmClaim_ARowCountsWhereItsStationCountsFromItsLogForItsCart
func CountsFromLogAt(tx *sql.Tx, station string, era, id int64) (bool, error) {
	from, found, err := cutoverAt(tx, station)
	if err != nil || found {
		return err == nil && (verdictKey{era, id}).above(from), err
	}
	var counts bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM station_log WHERE station_uid = $1 AND era = $2 AND id = $3)
		OR NOT EXISTS (SELECT 1 FROM inventory_delta_dedup WHERE station_uid = $1 AND scope_kind = $4)`,
		station, era, id, protocol.InvDeltaScopeBin).Scan(&counts); err != nil {
		return false, fmt.Errorf("read whether station %s counts from its log at row %d/%d: %w", station, era, id, err)
	}
	return counts, nil
}

// ByKeySQL is the row of table (station_log or station_log_verdicts) at the key
// the SQL expressions station, era and id name, with where it lies (at). It
// asks for the latest row at or below the key and keeps it if it is that one,
// so only the primary key can serve it. By three equalities Postgres may take
// an index that shares the station alone, and walk every row of a station its
// statistics do not know.
// PIN: TestApplyPage_APageReadsItsOwnRowsNotItsStations
func ByKeySQL(table, station, era, id string) string {
	return fmt.Sprintf(`SELECT r.* FROM (
			SELECT ctid AS at, * FROM %[1]s WHERE (station_uid, era, id) <= (%[2]s, %[3]s, %[4]s)
			 ORDER BY station_uid DESC, era DESC, id DESC LIMIT 1) r
		 WHERE r.station_uid = %[2]s AND r.era = %[3]s AND r.id = %[4]s`, table, station, era, id)
}

// above reports whether k is a later row than o: a later era, or in o's era a
// higher id.
func (k verdictKey) above(o verdictKey) bool {
	return k.era > o.era || (k.era == o.era && k.id > o.id)
}

// countDraws counts into their carts, in log order, the verdicts at keys (the
// rows a page stored, the waits it settled standing; one named twice is read
// once) that stand or charge a cart, of a live era, that count (CountsSQL),
// above the station's cutover row and not counted before, where the cart's
// latest declaration precedes them (the fold's rule): each carries the cart's
// count after it (core_count). With no cutover row it counts all of them,
// from the log's start (CountsFromLogAt's rule). Carts are locked before their
// declarations are read, so a count declared beside them is read or waits.
// Each change's effects run as it is counted (chargeCarts). Two statements,
// six where a verdict counts, and the effects'; one with no key above the row.
// PIN: TestCount_EachDrawAboveTheCutoverCountsOnce
// PIN: TestCount_AWaitSettledInThePageThatStoredItCountsOnce
// PIN: TestCount_AStationWithNoCutoverCountsFromItsLogStart
// PIN: TestCount_AReplacedBoxCountsFromItsLogStart
// PIN: TestCount_ARowAtOrBelowACountsAnchorIsNotCounted
// PIN: TestApplyPage_APageReadsItsOwnRowsNotItsStations
func countDraws(tx *sql.Tx, station string, keys []verdictKey, effects Effects, s *rowSteps) ([]Counted, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	from, _, err := cutoverAt(tx, station)
	if err != nil {
		return nil, err
	}
	// Chosen here and not by a range in the SQL: Postgres judges (era, id) >
	// (e, i) by the era alone, takes it for no rows, and reads the station by it.
	var eras, ids []int64
	seen := map[verdictKey]bool{}
	for _, k := range keys {
		if liveEra(k.era) && k.above(from) && !seen[k] {
			seen[k] = true
			eras, ids = append(eras, k.era), append(ids, k.id)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(`SELECT v.era, v.id, v.cart, v.parts, `+verdictStaySQL+`, v.kind,
		       `+logRowReasonSQL+`, `+logRowPartSQL+`
		FROM unnest($2::bigint[], $3::bigint[]) k(era, id)
		CROSS JOIN LATERAL (`+ByKeySQL("station_log_verdicts", "$1", "k.era", "k.id")+`) v
		LEFT JOIN LATERAL (`+ByKeySQL("station_log", "$1", "k.era", "k.id")+`) s ON true
		WHERE v.verdict = ANY($4::text[]) AND v.parts <> 0 AND v.cart IS NOT NULL
		  AND v.core_count IS NULL AND `+CountsSQL("v")+`
		ORDER BY v.era, v.id`, station, eras, ids, []string{VerdictStands, VerdictChargedTo})
	var draws []countable
	if err == nil {
		draws, err = readCountable(rows)
	}
	if err != nil {
		return nil, fmt.Errorf("read station %s's draws to count: %w", station, err)
	}
	if len(draws) == 0 {
		return nil, nil
	}
	return countInto(tx, station, draws, effects, s)
}

// logRowPartSQL is a counted row's part (row s of the station's log, "" for
// none): a draw's stroke's, a capture's or a hold carried's own, as
// CartRowsSQL reads it.
const logRowPartSQL = `COALESCE(s.body->'in'->>'part', s.body->>'part', '')::text`

// countable is a verdict countDraws may count: its row and kind, its cart,
// its parts, the stamp of its cart's stay, and the side and part its effects
// read (Change).
type countable struct {
	era, id, cart, parts, stay int64
	kind, reason, part         string
}

// readCountable reads rs's countable rows (era, id, cart, parts, stay, kind,
// reason, part) in the order read, and closes it.
func readCountable(rs *sql.Rows) ([]countable, error) {
	defer rs.Close()
	var out []countable
	for rs.Next() {
		var d countable
		if err := rs.Scan(&d.era, &d.id, &d.cart, &d.parts, &d.stay, &d.kind, &d.reason, &d.part); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rs.Err()
}

// countInto counts each draw into its cart (chargeCarts), its effects run:
// the carts' counts and the verdicts' core_count set, one statement each.
// Four statements, and the effects'.
func countInto(tx *sql.Tx, station string, draws []countable, effects Effects, s *rowSteps) ([]Counted, error) {
	held, out, err := chargeCarts(tx, station, draws, effects, s)
	if err != nil || len(out) == 0 {
		return nil, err
	}
	if err := writeCounts(tx, station, held, out); err != nil {
		return nil, err
	}
	return out, nil
}

// chargeCarts locks the draws' carts in id order, reads their declarations,
// and adds each draw its cart's latest declaration precedes (the fold's rule)
// to its cart's count, in the draws' order, each change's effects run as it
// is made (runEffects; none for nil effects): the carts as charged, by id,
// and each change made. A draw at fault leaves its cart as it was (rowSteps).
// Two statements, and the effects'.
func chargeCarts(tx *sql.Tx, station string, draws []countable, effects Effects, s *rowSteps) (map[int64]Counted,
	[]Counted, error) {
	var carts []int64
	for _, d := range draws {
		carts = append(carts, d.cart)
	}
	slices.Sort(carts)
	carts = slices.Compact(carts)
	held, err := lockCarts(tx, carts)
	if err != nil {
		return nil, nil, err
	}
	decls, err := declarationsOf(tx, carts)
	if err != nil {
		return nil, nil, err
	}
	var out []Counted
	for _, d := range draws {
		c, ok := held[d.cart]
		if !ok {
			continue
		}
		if from, declared := latestOf(decls[d.cart]); declared && !from.precedes(station, d.era, d.id, d.stay) {
			continue
		}
		ch := Change{Station: station, Era: d.era, ID: d.id, Kind: d.kind, Reason: protocol.BinUOPDeltaReason(d.reason),
			Part: d.part, Cart: d.cart, Payload: c.Payload, Before: int(c.Count), After: int(c.Count + d.parts)}
		was, declared := c, decls[d.cart]
		c.Count += d.parts
		counted := Counted{Cart: d.cart, Payload: c.Payload, Parts: d.parts, Count: c.Count, Era: d.era, ID: d.id}
		done, err := s.run(verdictKey{d.era, d.id}, d.kind, atCount, func() (err error) {
			if c.Count != int64(int32(c.Count)) {
				return fmt.Errorf("cart %d would count %d, past the integer a count is stored in", d.cart, c.Count)
			}
			held[d.cart] = c
			if effects != nil {
				counted, err = runEffects(tx, effects, ch, counted, held, decls)
			}
			return err
		})
		if err != nil {
			return nil, nil, err
		}
		if !done {
			held[d.cart], decls[d.cart] = was, declared
			continue
		}
		out = append(out, counted)
	}
	return held, out, nil
}

// runEffects runs ch's effects, its cart written first for a capture, and
// takes into the cart as held what they did: its payload, and a clear's
// count 0 and declaration, read again so the page's later rows fold from it.
// It returns the change as counted: Cleared, its count 0, where it cleared;
// else the payload after its effects. One statement for a capture, one more
// where it cleared, and the effects'.
func runEffects(tx *sql.Tx, effects Effects, ch Change, counted Counted, held map[int64]Counted,
	decls map[int64][]Declaration) (Counted, error) {
	if ch.Kind == KindCapture {
		if err := writeCartCounts(tx, ch.Station, held, []Counted{counted}); err != nil {
			return Counted{}, err
		}
	}
	e, err := effects.CountedTx(tx, ch)
	if err != nil {
		return Counted{}, err
	}
	c := held[ch.Cart]
	c.Payload = e.Payload
	if e.Cleared {
		c.Count, counted.Count, counted.Cleared = 0, 0, true
		ds, err := declarationsOf(tx, []int64{ch.Cart})
		if err != nil {
			return Counted{}, err
		}
		decls[ch.Cart] = ds[ch.Cart]
	} else {
		counted.Payload = e.Payload
	}
	held[ch.Cart] = c
	return counted, nil
}

// lockCarts locks carts' bins rows for update in id order and reads each
// one's count and payload; a cart with no row is left out. One statement.
func lockCarts(tx *sql.Tx, carts []int64) (map[int64]Counted, error) {
	rows, err := tx.Query(`SELECT id, uop_remaining, COALESCE(payload_code, '') FROM bins
		WHERE id = ANY($1::bigint[]) ORDER BY id FOR UPDATE`, carts)
	if err != nil {
		return nil, fmt.Errorf("lock %d carts to count: %w", len(carts), err)
	}
	defer rows.Close()
	held := map[int64]Counted{}
	for rows.Next() {
		var c Counted
		if err := rows.Scan(&c.Cart, &c.Count, &c.Payload); err != nil {
			return nil, fmt.Errorf("lock %d carts to count: %w", len(carts), err)
		}
		held[c.Cart] = c
	}
	return held, rows.Err()
}

// writeCounts sets each counted cart's count (writeCartCounts) and each
// counted verdict's core_count. Two statements.
func writeCounts(tx *sql.Tx, station string, held map[int64]Counted, counted []Counted) error {
	if err := writeCartCounts(tx, station, held, counted); err != nil {
		return err
	}
	var eras, ids, after []int64
	for _, c := range counted {
		eras, ids, after = append(eras, c.Era), append(ids, c.ID), append(after, c.Count)
	}
	if _, err := tx.Exec(`UPDATE station_log_verdicts v SET core_count = c.count
		FROM unnest($2::bigint[], $3::bigint[], $4::bigint[]) c(era, id, count)
		CROSS JOIN LATERAL (`+ByKeySQL("station_log_verdicts", "$1", "c.era", "c.id")+`) k
		WHERE v.ctid = k.at`, station, eras, ids, after); err != nil {
		return fmt.Errorf("record station %s's counts on %d verdicts: %w", station, len(counted), err)
	}
	return nil
}

// writeCartCounts sets each changed cart's count as held after the changes.
// One statement.
func writeCartCounts(tx *sql.Tx, station string, held map[int64]Counted, counted []Counted) error {
	var carts, counts []int64
	for _, c := range counted {
		if !slices.Contains(carts, c.Cart) {
			carts, counts = append(carts, c.Cart), append(counts, held[c.Cart].Count)
		}
	}
	if _, err := tx.Exec(`UPDATE bins b SET uop_remaining = c.count
		FROM unnest($1::bigint[], $2::bigint[]) c(id, count) WHERE b.id = c.id`, carts, counts); err != nil {
		return fmt.Errorf("count station %s's %d carts: %w", station, len(carts), err)
	}
	return nil
}

// applyCutover takes a cutover row the page stored, when it is where the
// station's count from its log starts (cutoverAt; a lower one that counts
// leaves it a row): the carry first, its effects run, then each of the
// station's carts declared at its count (declareCarts). It returns the row as
// taken, nil for none, and the carry's changes to carts' counts.
// PIN: TestCutover_ASecondApplyOfTheCutoverRowAddsNothing
func applyCutover(tx *sql.Tx, station string, era int64, rows []Row, effects Effects, s *rowSteps) (*Cutover, []Counted,
	error) {
	var row *Row
	for i := range rows {
		if rows[i].Kind == KindCutover {
			row = &rows[i]
			break
		}
	}
	if row == nil {
		return nil, nil, nil
	}
	at, found, err := cutoverAt(tx, station)
	if err != nil || !found || at != (verdictKey{era: era, id: row.ID}) {
		return nil, nil, err
	}
	cut := &Cutover{Era: era, ID: row.ID}
	var body cutoverBody
	if err := json.Unmarshal(row.Body, &body); err != nil {
		s.unread(era, *row, err)
	}
	counted, err := carry(tx, station, cut, body.Carried, effects)
	if err != nil {
		return nil, nil, err
	}
	if cut.Declared, err = declareCarts(tx, station, cut); err != nil {
		return nil, nil, err
	}
	return cut, counted, nil
}

// carry adds to each carried cart the parts its scope's net holds that Core
// had not applied (net less inventory_delta_dedup's applied_net; the whole
// net with no scope row), where the cart is still at the carry's epoch. Each
// change runs its effects (kind KindCutover): the carry's one ledger row, and
// a crossing of zero; none for nil effects. A cart gone, or one reloaded while
// the Edge was down that the carry would move, or a scope with no net
// applied, it lists, and flags the cart for a look (anomaly_at), with no row.
// Each scope's applied_net becomes its net, so a second apply adds nothing
// and writes no row. Carts are locked in id order. One to four statements,
// and the effects'.
// PIN: TestCutover_EachCarriedAmountIsAddedOnce
// PIN: TestCutover_ACartWhoseGenerationChangedIsListedAndGetsNothing
// PIN: TestCountFromLog_TheCarryWritesOneRowPerScopeThatMovedACount (uop)
func carry(tx *sql.Tx, station string, cut *Cutover, carries []Carry, effects Effects) ([]Counted, error) {
	if len(carries) == 0 {
		return nil, nil
	}
	carries = oneCarryPerScope(carries)
	held, counts, err := lockCarried(tx, station, carries)
	if err != nil {
		return nil, err
	}
	var (
		counted []Counted
		changes []Change
		flag    []int64
	)
	for _, c := range carries {
		h, ok := held[scopeKey{c.Bin, c.Epoch}]
		taken := Carried{Carry: c}
		add := c.Net - h.applied.Int64
		switch {
		case !ok:
			taken.Listed = "no such cart"
		case h.scoped && !h.applied.Valid:
			taken.Listed = "Core holds the scope with no net applied"
		case add != 0 && h.epoch != c.Epoch:
			taken.Listed = fmt.Sprintf("the cart is at generation %d, the carry at %d", h.epoch, c.Epoch)
		default:
			taken.Add = add
		}
		if taken.Listed != "" && ok {
			flag = append(flag, c.Bin)
		}
		if taken.Add != 0 {
			before := counts[c.Bin]
			counts[c.Bin] += taken.Add
			counted = append(counted, Counted{Cart: c.Bin, Payload: h.payload, Parts: taken.Add, Count: counts[c.Bin],
				Era: cut.Era, ID: cut.ID})
			changes = append(changes, Change{Station: station, Era: cut.Era, ID: cut.ID, Kind: KindCutover, Cart: c.Bin,
				Payload: h.payload, Before: int(before), After: int(counts[c.Bin])})
		}
		cut.Carried = append(cut.Carried, taken)
	}
	if err := writeCarry(tx, station, carries, held, counts, counted, flag); err != nil {
		return nil, err
	}
	for _, ch := range changes {
		if effects == nil {
			break
		}
		if _, err := effects.CountedTx(tx, ch); err != nil {
			return nil, err
		}
	}
	return counted, nil
}

// scopeKey is a bin scope of a station's old stream: the bin and its epoch.
type scopeKey struct{ bin, epoch int64 }

// heldScope is a carried cart as lockCarried read it: its epoch, payload,
// and the scope's applied net (scoped false: Core holds no scope row).
type heldScope struct {
	epoch   int64
	payload string
	applied sql.NullInt64
	scoped  bool
}

// oneCarryPerScope is carries with one per scope, the highest seq's, in bin
// and epoch order.
func oneCarryPerScope(carries []Carry) []Carry {
	out := slices.Clone(carries)
	slices.SortFunc(out, func(a, b Carry) int {
		if a.Bin != b.Bin {
			return int(sign(a.Bin - b.Bin))
		}
		if a.Epoch != b.Epoch {
			return int(sign(a.Epoch - b.Epoch))
		}
		return int(sign(b.Seq - a.Seq))
	})
	return slices.CompactFunc(out, func(a, b Carry) bool { return a.Bin == b.Bin && a.Epoch == b.Epoch })
}

// sign is n's sign: -1, 0 or 1.
func sign(n int64) int64 {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

// lockCarried locks the carried carts' bins rows for update in id order and
// reads each carry's scope, and each cart's count. A carry whose cart has no
// row is left out. One statement.
func lockCarried(tx *sql.Tx, station string, carries []Carry) (map[scopeKey]heldScope, map[int64]int64, error) {
	bins, epochs := make([]int64, len(carries)), make([]int64, len(carries))
	for i, c := range carries {
		bins[i], epochs[i] = c.Bin, c.Epoch
	}
	rows, err := tx.Query(`SELECT b.id, c.epoch, b.delta_epoch, b.uop_remaining, COALESCE(b.payload_code, ''),
		       d.applied_net, d.station_uid IS NOT NULL
		  FROM unnest($2::bigint[], $3::bigint[]) c(bin, epoch)
		  JOIN bins b ON b.id = c.bin
		  LEFT JOIN inventory_delta_dedup d ON d.station_uid = $1 AND d.scope_kind = $4
		       AND d.scope_key = c.bin::text AND d.epoch = c.epoch
		 ORDER BY b.id FOR UPDATE OF b`, station, bins, epochs, protocol.InvDeltaScopeBin)
	if err != nil {
		return nil, nil, fmt.Errorf("lock station %s's %d carried carts: %w", station, len(carries), err)
	}
	defer rows.Close()
	held, counts := map[scopeKey]heldScope{}, map[int64]int64{}
	for rows.Next() {
		var (
			k     scopeKey
			h     heldScope
			count int64
		)
		if err := rows.Scan(&k.bin, &k.epoch, &h.epoch, &count, &h.payload, &h.applied, &h.scoped); err != nil {
			return nil, nil, fmt.Errorf("lock station %s's %d carried carts: %w", station, len(carries), err)
		}
		held[k], counts[k.bin] = h, count
	}
	return held, counts, rows.Err()
}

// writeCarry writes what carry decided: the counts of the carts it added to,
// the flag on the carts it listed, and each held scope's applied_net as the
// net carried and its last_seq the later of Core's and the carry's. Three
// statements at most.
func writeCarry(tx *sql.Tx, station string, carries []Carry, held map[scopeKey]heldScope, counts map[int64]int64,
	counted []Counted, flag []int64) error {
	if len(counted) > 0 {
		var ids, after []int64
		for _, c := range counted {
			if !slices.Contains(ids, c.Cart) {
				ids, after = append(ids, c.Cart), append(after, counts[c.Cart])
			}
		}
		if _, err := tx.Exec(`UPDATE bins b SET uop_remaining = c.count
			FROM unnest($1::bigint[], $2::bigint[]) c(id, count) WHERE b.id = c.id`, ids, after); err != nil {
			return fmt.Errorf("add station %s's carry to %d carts: %w", station, len(ids), err)
		}
	}
	if len(flag) > 0 {
		if _, err := tx.Exec(`UPDATE bins SET anomaly_at = COALESCE(anomaly_at, now()) WHERE id = ANY($1::bigint[])`,
			flag); err != nil {
			return fmt.Errorf("flag station %s's %d listed carries: %w", station, len(flag), err)
		}
	}
	var bins, epochs, seqs, nets []int64
	for _, c := range carries {
		if _, ok := held[scopeKey{c.Bin, c.Epoch}]; ok {
			bins, epochs, seqs, nets = append(bins, c.Bin), append(epochs, c.Epoch), append(seqs, c.Seq), append(nets, c.Net)
		}
	}
	if len(bins) == 0 {
		return nil
	}
	if _, err := tx.Exec(`INSERT INTO inventory_delta_dedup (station_uid, scope_kind, scope_key, epoch, last_seq, applied_net, updated_at)
		SELECT $1, $2, c.bin::text, c.epoch, c.seq, c.net, now()
		  FROM unnest($3::bigint[], $4::bigint[], $5::bigint[], $6::bigint[]) c(bin, epoch, seq, net)
		ON CONFLICT (station_uid, scope_kind, scope_key, epoch) DO UPDATE
		   SET last_seq = GREATEST(inventory_delta_dedup.last_seq, EXCLUDED.last_seq),
		       applied_net = EXCLUDED.applied_net, updated_at = now()`,
		station, protocol.InvDeltaScopeBin, bins, epochs, seqs, nets); err != nil {
		return fmt.Errorf("record station %s's %d carried scopes: %w", station, len(bins), err)
	}
	return nil
}

// declareCarts declares each of the station's carts at its count, after the
// carry, in bin_declarations (op cutover, no ledger row): every carried cart
// Core holds and every cart at a node the station claims. One standing at a
// node only this station claims is anchored at the cutover row (the Edge's
// row); one at a node one other station claims, at that station's applied
// row whatever its era (era 0, row 0 before its first page, as
// audit's appendDeclaration anchors), read after the carry locked the cart,
// so the other station's rows above it count; any other, at none. One
// statement.
// PIN: TestCutover_EachCartIsDeclaredOnceAtTheCutoverAndFoldsToCoresCount
// PIN: TestCutover_ADeclarationAtAnotherStationsCartKeepsItsCharges
// PIN: TestCutover_AnotherStationsCartBeforeItsFirstPageCountsItsDraws
func declareCarts(tx *sql.Tx, station string, cut *Cutover) ([]int64, error) {
	var carried []int64
	for _, c := range cut.Carried {
		carried = append(carried, c.Bin)
	}
	rows, err := tx.Query(`WITH mine AS (
			SELECT n.id FROM nodes n WHERE $1 IN (`+helpers.ClaimingStationsSQL("n.name")+`)),
		carts AS (
			SELECT b.id, b.uop_remaining, b.node_id FROM bins b
			 WHERE b.id = ANY($4::bigint[]) OR b.node_id IN (SELECT id FROM mine)),
		st AS (
			SELECT c.id, min(s.station_uid) AS station_uid
			  FROM carts c JOIN nodes n ON n.id = c.node_id
			 CROSS JOIN LATERAL (`+helpers.ClaimingStationsSQL("n.name")+`) s(station_uid)
			 GROUP BY c.id HAVING count(DISTINCT s.station_uid) = 1)
		INSERT INTO bin_declarations (bin_id, count, op, station_uid, era, anchor, edge, stamp)
		SELECT c.id, c.uop_remaining, $5, st.station_uid,
		       CASE WHEN st.station_uid = $1 THEN $2 WHEN st.station_uid IS NOT NULL THEN COALESCE(a.era, 0) END,
		       CASE WHEN st.station_uid = $1 THEN $3 WHEN st.station_uid IS NOT NULL THEN COALESCE(a.applied_id, 0) END,
		       COALESCE(st.station_uid = $1, false),
		       COALESCE((SELECT max(p.seq) FROM bin_placements p WHERE p.bin_id = c.id), 0)
		  FROM carts c LEFT JOIN st ON st.id = c.id
		  LEFT JOIN station_log_applied a ON a.station_uid = st.station_uid AND a.station_uid <> $1
		 ORDER BY c.id
		RETURNING bin_id`, station, cut.Era, cut.ID, carried, KindCutover)
	if err != nil {
		return nil, fmt.Errorf("declare station %s's carts at its cutover row: %w", station, err)
	}
	defer rows.Close()
	var declared []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("declare station %s's carts at its cutover row: %w", station, err)
		}
		declared = append(declared, id)
	}
	slices.Sort(declared)
	return declared, rows.Err()
}

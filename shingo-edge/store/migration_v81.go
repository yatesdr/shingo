package store

import (
	"database/sql"
	"fmt"
	"strings"

	"shingo/protocol/migrate"
)

// Migration 81: keeper_states.left_spots, the keep-staged spots a line left
// with a bin that may still stand there, each until Core has nothing to do at
// it (store/processes.LeaveSpot). Every row starts with none: what an Edge
// before this one had left was in its memory. The table is rebuilt with its
// text as v81 has it, the new column's comment and the table's in it. The down
// step drops the column and puts v75's text back.
// PIN: TestV81_EveryHoldStaysAndNoSpotIsOwed, TestV81_TheDownStepDropsTheColumn

// v81KeeperDDL is keeper_states as v81 leaves it.
var v81KeeperDDL = strings.NewReplacer(
	`    -- (SettleCancelHold), the restarts and the idle rule's end, and deleted
    -- with a retired or demoted position; every writer is named in the
    -- engine's census (keeperRowDoors). Read with the runtime row and by the
    -- keep-staged keeper.
`, `    -- (SettleCancelHold), the restarts and the idle rule, and deleted with a
    -- retired or demoted position once it owes no left spot; every writer is
    -- named in the engine's census (keeperRowDoors). Read with the runtime
    -- row, by the keep-staged keeper and for who keeps a spot.
`,
	`    PRIMARY KEY (process_node_id, keeper)
`, `    -- left_spots: the keep-staged spots this line kept last and no line keeps
    -- now, a JSON array of node names, on its keep-staged row. Written in the
    -- save, START or CANCEL that left them (LeaveSpot); a name goes when Core
    -- has nothing to do there (ForgetLeftSpot).
    left_spots      TEXT NOT NULL DEFAULT '[]',
    PRIMARY KEY (process_node_id, keeper)
`).Replace(v75KeeperDDL)

// v81HasColumn counts keeper_states.left_spots: 1 once v81 has run.
const v81HasColumn = `SELECT COUNT(*) FROM pragma_table_info('keeper_states') WHERE name = 'left_spots'`

func v81Up(tx *sql.Tx) error {
	var n int
	if err := tx.QueryRow(v81HasColumn).Scan(&n); err != nil || n > 0 {
		return err
	}
	return rebuildTable(tx, "keeper_states", v81KeeperDDL)
}

func v81Verify(q migrate.Querier) bool {
	var n int
	return q.QueryRow(v81HasColumn).Scan(&n) == nil && n == 1
}

func v81Down(tx *sql.Tx) error {
	var n int
	if err := tx.QueryRow(v81HasColumn).Scan(&n); err != nil || n == 0 {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE keeper_states DROP COLUMN left_spots`); err != nil {
		return fmt.Errorf("drop keeper_states.left_spots: %w", err)
	}
	return rebuildTable(tx, "keeper_states", v75KeeperDDL)
}

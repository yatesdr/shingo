// Command seeddev seeds the local-dev demo plant (Core's Postgres and an Edge's
// SQLite) from a declarative plant spec, for local dev and simulation only.
// It loads Core's config and the spec, validates the spec, then seeds Core
// first, since the Edge's process_nodes name Core nodes. The Edge is seeded by
// raw SQL against its already-migrated database: seeddev does not import the
// shingo-edge module. Creates are existence-checked, so a re-run is safe.
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"

	"shingocore/config"
	"shingocore/plantspec"
	"shingocore/store"
)

func main() {
	log.SetPrefix("[seeddev] ")
	log.SetFlags(0)

	configPath := flag.String("config", "", "core config YAML (required)")
	edgeDBPath := flag.String("edge-db", "", "edge SQLite path (required unless --core-only)")
	plantPath := flag.String("plant", "plants/master.yaml", "plant spec file")
	edgeStation := flag.String("edge", "", "station uid of the Edge to seed (default the plant's own station_uid)")
	coreOnly := flag.Bool("core-only", false, "seed core (Postgres) only")
	edgeOnly := flag.Bool("edge-only", false, "seed edge (SQLite) only")
	wipe := flag.Bool("wipe", false, "wipe operational data before re-seeding (F3-gated)")
	yes := flag.Bool("yes", false, "skip the interactive --wipe confirmation (Makefile path)")
	flag.Parse()

	if *configPath == "" {
		log.Fatal("--config is required")
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	// Load + validate the plant spec BEFORE touching any database, so a bad spec
	// fails loudly with every problem at once rather than a partial seed.
	plant, err := plantspec.Load(*plantPath)
	if err != nil {
		log.Fatalf("%v", err)
	}
	if err := plant.Validate(); err != nil {
		log.Fatalf("%v", err)
	}
	log.Printf("plant %q validated: %d zones, %d stations, %d payloads, %d bins, %d claims",
		*plantPath, len(plant.Zones), len(plant.Stations), len(plant.Payloads), len(plant.Bins), len(plant.Claims))

	// Core is seeded from the whole plant; the Edge from its own processes. A
	// station the plant does not name is refused rather than seeded empty.
	station := *edgeStation
	if station == "" {
		station = plant.Station()
	}
	if !slices.Contains(plant.Edges(), station) {
		log.Fatalf("--edge %s: the plant runs no process there (its edges: %s)", station, strings.Join(plant.Edges(), ", "))
	}
	edgePlant := plant.ForEdge(station)

	// --wipe is gated as destructive: sim mode and the env gate, then a typed
	// confirmation (as core's --reset-db). --yes is the Makefile path.
	if *wipe {
		if !cfg.Sim.Enabled || os.Getenv("SHINGO_ALLOW_SIM") != "1" {
			log.Fatal("--wipe refused: requires sim.enabled=true in the config AND SHINGO_ALLOW_SIM=1")
		}
		if !*yes && !confirmWipe() {
			log.Fatal("aborted")
		}
		log.Printf("--wipe: TODO(T4.5) — operational-table truncation not yet implemented; seeding is idempotent so a fresh dev-reset is the current path")
	}

	// node-name → core bin id, filled by seedCore, used by seedEdge to bind
	// each produce/consume node's runtime active_bin_id to the bin at it.
	binIDByNode := make(map[string]int64)

	// Core (Postgres) first: edge references core node names.
	var coreDB *store.DB
	if !*edgeOnly {
		coreDB, err = store.Open(&cfg.Database)
		if err != nil {
			log.Fatalf("open core db: %v", err)
		}
		defer coreDB.Close()
		if err := seedCore(coreDB, plant, binIDByNode); err != nil {
			log.Fatalf("seed core: %v", err)
		}
		log.Printf("core seeded OK")
	}

	// Edge (SQLite) via raw SQL against the already-migrated edge DB.
	if !*coreOnly {
		if *edgeDBPath == "" {
			log.Fatal("--edge-db is required to seed edge (or pass --core-only)")
		}
		if err := seedEdge(*edgeDBPath, edgePlant, binIDByNode); err != nil {
			log.Fatalf("seed edge: %v", err)
		}
		log.Printf("edge %s seeded OK", station)
	}

	// Cross-DB validation when both halves were seeded (catches a seeding bug
	// where an edge node name doesn't resolve to a core node).
	if coreDB != nil && !*coreOnly {
		if err := crossValidate(coreDB, *edgeDBPath); err != nil {
			log.Fatalf("cross-DB validation: %v", err)
		}
		log.Printf("cross-DB validation OK")
	}
	log.Printf("seed complete")
}

func confirmWipe() bool {
	fmt.Fprint(os.Stderr, "[seeddev] --wipe will delete operational data. Type 'yes' to confirm: ")
	var ans string
	_, _ = fmt.Scanln(&ans)
	return strings.TrimSpace(ans) == "yes"
}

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
	"maps"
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
	if err := applyUnseededPaired(plant, os.Getenv(unseededPairedEnv)); err != nil {
		log.Fatalf("%s: %v", unseededPairedEnv, err)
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
	if err := applyNoClaims(plant, edgePlant, os.Getenv(noClaimsEnv)); err != nil {
		log.Fatalf("%s: %v", noClaimsEnv, err)
	}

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

// unseededPairedEnv names the processes, comma-separated, whose paired
// positions the Edge seed leaves unmade (plantspec.Process.UnseededPairedNodes)
// for this run. Empty is today's seed. The compose file passes it to both seed
// services from the shell that runs them.
const unseededPairedEnv = "SHINGO_SEED_UNSEEDED_PAIRED"

// applyUnseededPaired sets UnseededPairedNodes on each process the list names.
// A name the plant does not hold, or a process with no paired position that
// only a pairing names, is refused: the run asked for an unseeded back
// position and would otherwise seed every one and read as clean.
// PIN: TestSeedEdge_UnseededPairedEnvRefusesAProcessWithNothingToLeave
func applyUnseededPaired(p *plantspec.Plant, list string) error {
	styleProc := map[string]string{}
	for _, s := range p.Styles {
		styleProc[s.Name] = s.Process
	}
	claimed := map[string]bool{}
	for _, c := range p.Claims {
		claimed[styleProc[c.Style]+"|"+c.CoreNode] = true
	}
	for name := range strings.SplitSeq(list, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		i := slices.IndexFunc(p.Processes, func(pr plantspec.Process) bool { return pr.Name == name })
		if i < 0 {
			return fmt.Errorf("process %q is not in the plant", name)
		}
		var paired []string
		for _, c := range p.Claims {
			if styleProc[c.Style] == name && c.PairedCoreNode != "" && !claimed[name+"|"+c.PairedCoreNode] &&
				!slices.Contains(paired, c.PairedCoreNode) {
				paired = append(paired, c.PairedCoreNode)
			}
		}
		if len(paired) == 0 {
			return fmt.Errorf("process %q has no paired position that only a pairing names; nothing would be left unseeded", name)
		}
		p.Processes[i].UnseededPairedNodes = true
		log.Printf("process %s: the Edge seed leaves its paired positions %s unmade", name, strings.Join(paired, ", "))
	}
	return nil
}

// noClaimsEnv names the processes, comma-separated, the Edge seed gives no
// claims for this run: no style_node_claims, so none of the process_nodes,
// runtime states or operator stations a claim makes, while the process, its
// styles and its production counter are seeded: a line counting with no seat.
// Core is seeded as always, carts included. The compose file passes it to both
// seed services from the shell that runs them.
const noClaimsEnv = "SHINGO_SEED_NO_CLAIMS"

// applyNoClaims drops from edge, the plant this Edge is seeded from, the
// claims of each process the list names; whole is the plant Core is seeded
// from. A name whole does not hold, or a process with no claim, is refused:
// the run asked for a line with no claims and would otherwise seed one with
// them. A process another Edge runs is left to that Edge's seed.
// PIN: TestSeedEdge_NoClaimsEnvRefusesAProcessWithNothingToLeaveOut
func applyNoClaims(whole, edge *plantspec.Plant, list string) error {
	styleProc := map[string]string{}
	for _, s := range whole.Styles {
		styleProc[s.Name] = s.Process
	}
	isNamed := func(name string) func(plantspec.Process) bool {
		return func(pr plantspec.Process) bool { return pr.Name == name }
	}
	drop := map[string]bool{}
	for name := range strings.SplitSeq(list, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if !slices.ContainsFunc(whole.Processes, isNamed(name)) {
			return fmt.Errorf("process %q is not in the plant", name)
		}
		if !slices.ContainsFunc(whole.Claims, func(c plantspec.Claim) bool { return styleProc[c.Style] == name }) {
			return fmt.Errorf("process %q has no claim; nothing would be left out", name)
		}
		if !slices.ContainsFunc(edge.Processes, isNamed(name)) {
			log.Printf("process %s runs on another Edge: its claims are that Edge's seed's to leave out", name)
			continue
		}
		drop[name] = true
	}
	if len(drop) == 0 {
		return nil
	}
	left := map[string]int{}
	var kept []plantspec.Claim
	for _, c := range edge.Claims {
		if drop[styleProc[c.Style]] {
			left[styleProc[c.Style]]++
			continue
		}
		kept = append(kept, c)
	}
	edge.Claims = kept
	for _, name := range slices.Sorted(maps.Keys(left)) {
		log.Printf("process %s: the Edge seed leaves out its %d claims (%s)", name, left[name], noClaimsEnv)
	}
	return nil
}

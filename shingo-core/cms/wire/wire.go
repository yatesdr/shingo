// Package wire turns cms_transactions rows into the JSON array the middleware
// accepts.
//
// It is pure: no database, no clock, no config globals, no closure over a
// lookup. Everything a row needs is on the row, stamped by the builder
// (cms_transactions.storeroom is there so no query runs inside the loop over
// a POST body), so the package tests as a table of inputs. It is named wire,
// not cms, because store/cms holds the persistence types.
package wire

import (
	"sort"
	"strings"

	"shingocore/store/cms"
)

// MiddlewareTx is one line of the middleware's inventory_transactions array.
//
// The field names and JSON keys follow the vendor's sample. THEY ARE NOT
// SHINGO'S VOCABULARY and should not be renamed to match it: StockLocation is
// what CMS calls a storeroom, Resource is what it calls the thing that did the
// moving, and Bin is its own bin concept rather than shingo's carrier. Keeping
// their names lets a person compare this struct with the vendor document line
// by line (PIN: TestBuild_JSONKeysAreTheVendorsNotOurs).
type MiddlewareTx struct {
	// TicketNumber is 1 for everything, per the vendor's sample. It is not an
	// identifier we control and should not be used as one: it does not
	// distinguish two postings, so it cannot serve as an idempotency key.
	TicketNumber int `json:"TicketNumber"`
	// EntryNumber is the cms_transactions row id (Build).
	EntryNumber   int    `json:"EntryNumber"`
	PartNumber    string `json:"PartNumber"`
	StockLocation string `json:"StockLocation"`
	Bin           string `json:"Bin"`
	// Quantity is UNSIGNED. Direction lives in TransactionType, which is the
	// vendor's model: a decrease is a positive quantity of a decrease, not a
	// negative quantity. Shipping a signed value here would double the sign.
	Quantity        int64  `json:"Quantity"`
	TransactionType string `json:"TransactionType"`
	Resource        string `json:"Resource"`
	ReasonCode      string `json:"ReasonCode"`
	UnitOfMeasure   string `json:"UnitOfMeasure"`
	UserID          string `json:"UserId"`
	Department      string `json:"Department"`
	Operation       string `json:"Operation"`
}

// Config is the vocabulary CMS expects, passed in rather than read from a
// package-level variable so a test can state it and a second plant could
// differ without this package knowing there is more than one.
type Config struct {
	// Department and Operation are blank in the vendor's sample and in the
	// shipped defaults; they are fields so that a value for them, like every
	// other CMS code here, is a yaml edit rather than a release.
	Department    string
	Operation     string
	ReasonCode    string
	IncreaseType  string
	DecreaseType  string
	UnitOfMeasure string
	UserID        string

	// Bin is the CMS bin code every row of this site's feed carries. CMS's
	// model is Stock Room -> Bin, both MASTER DATA CMS OWNS, and the field is a
	// key into its bin list, so neither shingo's carrier label nor its node
	// name fits it (PIN: TestBuild_BinIsTheCMSCodeNotTheNodeOrTheCarrier).
	// It is one value for the site: shingo cannot read CMS's bin master, so a
	// per-node mapping would be values nobody can verify. Empty sends an empty
	// Bin, which the middleware refuses, rather than a plausible wrong value
	// (PIN: TestBuild_NoConfiguredBinSendsAnEmptyBin).
	Bin string
}

// Build converts transaction rows into the middleware array.
//
// Rows are ordered by row id, not slice position, and each row's EntryNumber
// is its id, so the same rows serialise identically however they arrive:
// body_sha is then a usable dedup key, and a retry re-sends the same body, not
// a permutation of it (PIN: TestBuild_IsDeterministicUnderPermutation). It
// sorts a copy, leaving the caller's slice alone. Zero-delta rows are dropped:
// a transfer of nothing has no direction to put in TransactionType
// (PIN: TestBuild_DropsZeroDeltaRows).
func Build(txns []*cms.Transaction, cfg Config) []MiddlewareTx {
	ordered := make([]*cms.Transaction, 0, len(txns))
	for _, t := range txns {
		if t == nil || t.Delta == 0 {
			continue
		}
		ordered = append(ordered, t)
	}
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })

	out := make([]MiddlewareTx, 0, len(ordered))
	for _, t := range ordered {
		qty := t.Delta
		txnType := cfg.IncreaseType
		if qty < 0 {
			qty = -qty
			txnType = cfg.DecreaseType
		}
		out = append(out, MiddlewareTx{
			// A constant 1, per the vendor's sample: whether CMS assigns the
			// ticket, expects the caller to, or wants one per movement is an
			// open question with IT, and this is where its answer lands.
			TicketNumber: 1,
			// The row id, not the index in this array: an index sends every
			// single-row post the pair (1, 1), whose meaning to CMS nobody has
			// confirmed. The id is unique and stable, so the same rows rebuild
			// the same bytes (PIN: TestBuild_TwoSeparateBodiesNeverShareAnEntryNumber).
			EntryNumber: int(t.ID),
			// The line's part, not the payload code: a kit's lines would each
			// name the payload and book it once per line. Only lines resolved to
			// parts reach here (material.BuildMovementTransactions).
			// PIN: TestBuild_MultiLinePayloadIsNotPostedPerLine
			PartNumber:    t.CatID,
			StockLocation: t.Storeroom,
			// The configured CMS bin code (Config.Bin); location_node_name on
			// the row is the same place in shingo's own vocabulary.
			Bin:             cfg.Bin,
			Quantity:        qty,
			TransactionType: txnType,
			// Blank for an operator drag: no robot moved it, and an invented
			// resource would be a claim about the plant that is not true.
			Resource:      resourceFor(t.RobotID),
			ReasonCode:    cfg.ReasonCode,
			UnitOfMeasure: cfg.UnitOfMeasure,
			UserID:        cfg.UserID,
			// Empty by default, per the vendor's sample, and declared rather
			// than omitted so the body's shape does not change when a site
			// sets them.
			Department: cfg.Department,
			Operation:  cfg.Operation,
		})
	}
	return out
}

// resourceFor spells a robot id the way the middleware will accept it.
// Resource is capped at 5 characters and an id like `AMR-07` is six; the
// hyphen is a separator, not identity, so `AMR07` names the same robot
// (PIN: TestBuild_ResourceDropsTheHyphenFromTheRobotID). An id still too long
// is sent as is and refused: truncating would name another robot, or none,
// while looking valid, and a 400 naming the field beats a wrong ledger row.
func resourceFor(robotID string) string {
	return strings.ReplaceAll(robotID, "-", "")
}

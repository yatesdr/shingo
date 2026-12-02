package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"shingo/protocol"
)

// ── THE FINGERPRINT ──────────────────────────────────────────────────────────
//
// A preview is a plan over the rows as they were when the operator looked,
// so a save or a start carries the fingerprint the preview returned and is
// refused when it no longer matches. It is recomputed from the stored rows on
// every check and never stored: it survives a restart, refuses the second of
// two stations composing one style, and turns a from-side cutover between
// save and start into PREVIEW STALE.

// FlowFingerprintColumns is the claim column list the fingerprint serialises,
// in order: fingerprintClaim's json tags, so a column added to the struct
// reaches the fingerprint and this list at once. It is store/processes'
// cloneClaimColumns plus id, less the columns no plan reads (key_task,
// pack_tolerance_pct, hold_limit), since a save of one changes no plan and
// hashing it would stale every open preview.
// PIN: TestFlowFingerprintColumnsAreCloneClaimColumnsPlusID, TestFlowFingerprintColumns_AreTheStructsOwnTags.
func FlowFingerprintColumns() []string {
	t := reflect.TypeOf(fingerprintClaim{})
	out := make([]string, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			out = append(out, name)
		}
	}
	return out
}

// fingerprintClaim is a claim on exactly FlowFingerprintColumns, in that
// order. The json tags ARE the column names; a column added to one list and
// not the other fails the drift test.
type fingerprintClaim struct {
	ID                  int64              `json:"id"`
	CoreNodeName        string             `json:"core_node_name"`
	Role                protocol.ClaimRole `json:"role"`
	SwapMode            protocol.SwapMode  `json:"swap_mode"`
	PayloadCode         string             `json:"payload_code"`
	ReorderPoint        int                `json:"reorder_point"`
	AutoReorder         bool               `json:"auto_reorder"`
	InboundStaging      string             `json:"inbound_staging"`
	OutboundStaging     string             `json:"outbound_staging"`
	InboundSource       string             `json:"inbound_source"`
	OutboundDestination string             `json:"outbound_destination"`
	// Quality containment's divert destination is in: a save that changed it
	// changed what a plan would do (Core reads the divert).
	ContainmentDestination string `json:"containment_destination"`
	// The partial route is in for the same reason. omitempty: a blank route
	// hashes as a claim without the field.
	PartialDestination string `json:"partial_destination,omitempty"`
	// CurtainRequired is in: it decides whether a release waits for a tag.
	CurtainRequired bool `json:"curtain_required"`
	// StrictPack is in: it decides whether a tick past the pack charges the bin
	// or is held. omitempty, as PartialDestination.
	StrictPack                     bool                 `json:"strict_pack,omitempty"`
	AllowedPayloadCodes            []string             `json:"allowed_payload_codes"`
	KeepStagedNode                 string               `json:"keep_staged_node"`
	PairedCoreNode                 string               `json:"paired_core_node"`
	AutoConfirm                    bool                 `json:"auto_confirm"`
	Sequence                       int                  `json:"sequence"`
	LinesideSoftThreshold          int                  `json:"lineside_soft_threshold"`
	ReuseCompatibleBins            bool                 `json:"reuse_compatible_bins"`
	AutoPush                       bool                 `json:"auto_push"`
	ChangeoverEvacNodes            []string             `json:"changeover_evac_nodes"`
	RefillBy                       protocol.RefillBy    `json:"refill_by"`
	KeyRoute                       []string             `json:"key_route"`
	ChangeoverCarryoverDisposition CarryoverDisposition `json:"changeover_carryover_disposition"`
	// The paired position's tool-change hold is in: it moves where a tool
	// change holds a bin. omitempty, as PartialDestination.
	ChangeoverPairedStaging string `json:"changeover_paired_staging,omitempty"`
	SourcePresetID          *int64 `json:"source_preset_id"`
	SourcePresetVersion     *int   `json:"source_preset_version"`
}

type fingerprintDoc struct {
	ProcessID   int64              `json:"process_id"`
	FromStyleID *int64             `json:"from_style_id"`
	From        []fingerprintClaim `json:"from"`
	ToStyleID   int64              `json:"to_style_id"`
	To          []fingerprintClaim `json:"to"`
}

// FlowFingerprint is the hex sha256 over the canonical JSON of the rows:
// process id, from style id, from claims sorted by core node, to style id, to
// claims sorted; both sides, because the planner switches on the outgoing
// claim's mode. Not in it: attribution (source, called_by, updated_at,
// retired_at) and the level's falling edge, which are not the flow, and the
// routing set, an offer list no saved claim is refused by, which it takes no
// argument for. Pure; a marshal failure is returned as an error, not a panic.
// PIN: TestFlowFingerprint_IgnoresAttributionAndRuntime.
func FlowFingerprint(processID int64, fromStyleID *int64, fromClaims []NodeClaim, toStyleID int64, toClaims []NodeClaim) (string, error) {
	doc := fingerprintDoc{
		ProcessID:   processID,
		FromStyleID: clonePtr(fromStyleID),
		From:        fingerprintClaims(fromClaims),
		ToStyleID:   toStyleID,
		To:          fingerprintClaims(toClaims),
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("flow fingerprint: marshal: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func fingerprintClaims(claims []NodeClaim) []fingerprintClaim {
	out := make([]fingerprintClaim, 0, len(claims))
	for _, c := range claims {
		out = append(out, fingerprintClaim{
			ID: c.ID, CoreNodeName: c.CoreNodeName, Role: c.Role, SwapMode: c.SwapMode, PayloadCode: c.PayloadCode,
			ReorderPoint: c.ReorderPoint, AutoReorder: c.AutoReorder,
			InboundStaging: c.InboundStaging, OutboundStaging: c.OutboundStaging,
			InboundSource: c.InboundSource, OutboundDestination: c.OutboundDestination,
			ContainmentDestination: c.ContainmentDestination,
			PartialDestination:     c.PartialDestination,
			CurtainRequired:        c.CurtainRequired,
			StrictPack:             c.StrictPack,
			AllowedPayloadCodes:    cloneStrings(c.AllowedPayloadCodes),
			KeepStagedNode:         c.KeepStagedNode, PairedCoreNode: c.PairedCoreNode,
			AutoConfirm: c.AutoConfirm, Sequence: c.Sequence,
			LinesideSoftThreshold: c.LinesideSoftThreshold,
			ReuseCompatibleBins:   c.ReuseCompatibleBins, AutoPush: c.AutoPush,
			ChangeoverEvacNodes:            cloneStrings(c.ChangeoverEvacNodes),
			RefillBy:                       c.RefillBy.OrDefault(),
			KeyRoute:                       cloneStrings(c.KeyRoute),
			ChangeoverCarryoverDisposition: c.ChangeoverCarryoverDisposition,
			ChangeoverPairedStaging:        c.ChangeoverPairedStaging,
			SourcePresetID:                 clonePtr(c.SourcePresetID), SourcePresetVersion: clonePtr(c.SourcePresetVersion),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CoreNodeName != out[j].CoreNodeName {
			return out[i].CoreNodeName < out[j].CoreNodeName
		}
		return out[i].ID < out[j].ID
	})
	return out
}

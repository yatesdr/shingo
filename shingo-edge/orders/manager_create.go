package orders

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"

	"shingo/protocol"
	"shingoedge/release"
	"shingoedge/store"
	storemessaging "shingoedge/store/messaging"
	"shingoedge/store/orders"
	"shingoedge/store/stationlog"
)

// RetrieveSpec is what a retrieve is created from: the order's facts, named,
// in place of a row of positionals.
type RetrieveSpec struct {
	// Process is the Edge's process node the order is for (nil for none).
	Process *int64
	// Delivery is where the carrier goes.
	Delivery string
	// Source names the supermarket node group (or node) Core pulls the bin
	// from; empty lets Core search everywhere. A loader's claim should pass
	// its InboundSource, or Core may pull a matching bin from anywhere,
	// the empty-tote return included.
	Source string
	// Staging is written on this Edge's row alone, where the orders page shows
	// it; it is not on the wire, as Core reads none.
	Staging string
	// Payload is the part; empty derives it from the process node's claim
	// (lookupPayloadMeta).
	Payload string
	// Quantity is carried verbatim: the manual order page's count, 1 for every
	// other door.
	Quantity int64
	// Empty asks for an empty carrier rather than a full of the part.
	Empty bool
	// Want is the height the empty is wanted at, stated (protocol.Height): none
	// lets Core derive it where the carrier is set down; a stated one is taken
	// exactly or waited for. SEND BACK's pull states tops & bottoms only. Kept
	// on this Edge's row, where SEND BACK knows its pull by it.
	Want protocol.Height
	// AutoConfirm confirms the delivery on this Edge (handleDelivered);
	// SkipAutoConfirm asks Core's sweep not to (protocol.OrderRequest).
	AutoConfirm, SkipAutoConfirm bool
	// Origin is required (Origin).
	Origin Origin
	// Press is the press the order serves, named by a maker whose Process is
	// not the press's own row (an index press's outside position); blank reads
	// it from Process's claim (pressOf).
	Press string
}

// CreateRetrieveOrder creates a new retrieve order and enqueues it to the
// outbox. A full and an empty are a retrieve with RetrieveEmpty off or on, on
// the row and on the wire (Core promotes retrieve plus the flag to
// retrieve_empty); the want rides both as stated.
func (m *Manager) CreateRetrieveOrder(s RetrieveSpec) (*orders.Order, error) {
	orderUUID := uuid.New().String()
	claim := m.resolveClaimForNode(s.Process)
	payloadDesc, payloadCode := m.payloadMetaOf(claim, s.Payload)
	press := s.Press
	if press == "" {
		press = pressOf(claim)
	}

	env, envErr := m.sender.build(protocol.TypeOrderRequest, &protocol.OrderRequest{
		OrderUUID:       orderUUID,
		OrderType:       TypeRetrieve,
		PayloadDesc:     payloadDesc,
		PayloadCode:     payloadCode,
		RetrieveEmpty:   s.Empty,
		Want:            s.Want,
		Quantity:        s.Quantity,
		DeliveryNode:    s.Delivery,
		SourceNode:      s.Source,
		ProcessNode:     press,
		SkipAutoConfirm: s.SkipAutoConfirm,
		OriginID:        s.Origin.ID,
		OriginClass:     s.Origin.Class,
	})
	orderID, err := m.createAndQueue(env, envErr, func(tx *sql.Tx) (int64, error) {
		return orders.Create(tx, orderUUID, TypeRetrieve,
			s.Process, s.Empty,
			s.Quantity, s.Delivery, s.Staging, s.Source, s.Want, s.AutoConfirm, payloadCode,
			s.Origin.ID, s.Origin.Class)
	})
	if err != nil {
		return nil, fmt.Errorf("create order: %w", err)
	}
	m.autoSubmit(orderID, orderUUID)

	m.DebugLog.Log("create: type=%s id=%d uuid=%s delivery=%s press=%s want=%q", TypeRetrieve, orderID, orderUUID, s.Delivery, press, s.Want)
	m.emitter.EmitOrderCreated(orderID, orderUUID, TypeRetrieve, nil, s.Process)

	return m.db.GetOrder(orderID)
}

// CreateMoveOrder creates a move order. autoConfirm goes on the row so
// handleDelivered confirms it where no operator is there to; origin is
// required (Origin).
func (m *Manager) CreateMoveOrder(processNodeID *int64, quantity int64, sourceNode, deliveryNode string, autoConfirm bool, origin Origin) (*orders.Order, error) {
	return m.createMoveOrder(processNodeID, quantity, sourceNode, deliveryNode, "", nil, autoConfirm, false, namedBin{}, "", origin)
}

// CreateMoveOrderWithUOP creates a move order naming the bin, and carrying the
// count, that counted reads and writes in the create's transaction (CountRow),
// so Core lifts that bin and clears or syncs its manifest at the claim;
// autoConfirm as CreateMoveOrder's; origin is required (Origin). A caller that
// knows the payload should pass it: an empty one is backfilled from the claim,
// which mid-changeover is the incoming style's, and a carrier already standing
// on the line would go out stamped with the incoming part.
func (m *Manager) CreateMoveOrderWithUOP(processNodeID *int64, quantity int64, sourceNode, deliveryNode, payloadCode string, counted *CountRow, autoConfirm bool, origin Origin) (*orders.Order, error) {
	return m.createMoveOrder(processNodeID, quantity, sourceNode, deliveryNode, payloadCode, counted, autoConfirm, false, namedBin{}, "", origin)
}

// CountRow is the carrier a move lifts and its count, read and written in the
// transaction that creates the move.
// PIN: TestMaterialRelease_TheCountIsARowOfTheLogTheMoveNames
type CountRow struct {
	// Write runs after the order's row, in its transaction: it answers the bin
	// the move names (protocol.OrderRequest.BinID, 0 for none), the count it
	// carries (RemainingUOP, nil for none) and the row of the station log it
	// wrote that count as (LogEra and LogID, zero for none). Its error rolls the
	// create back.
	Write func(tx *sql.Tx) (binID int64, count *int, at stationlog.Ref, err error)
	// Under runs the create's transaction (createAndQueueIn's under) inside
	// what Write's writes need around it: the engine's count lock, which is
	// taken before the database's one connection, and what the count does
	// after its commit. Nil runs it bare.
	Under func(create func() error) error
}

// under is counted's Under, nil for none.
func (counted *CountRow) under() func(func() error) error {
	if counted == nil {
		return nil
	}
	return counted.Under
}

// CreateMoveOrderForBinServing moves bin, as a read saw it on sourceNode: Core
// lifts that bin only while it stands there, else the move ends skipped
// (protocol.OrderRequest.BinID). carried is the part Core
// reported on it, blank for an empty, and is not back-filled from the node's
// claim, which mid-changeover is the target style's. press is the press it
// serves (protocol.OrderRequest.ProcessNode), named because the row is not the
// press's own (an index press's outside position); blank reads it from the
// row's claim. Auto-confirmed: no operator receives a cart going back.
func (m *Manager) CreateMoveOrderForBinServing(press string, processNodeID *int64, sourceNode, deliveryNode, carried string, bin SeenBin, origin Origin) (*orders.Order, error) {
	return m.createMoveOrder(processNodeID, 1, sourceNode, deliveryNode, carried, nil, true, true, namedBin{SeenBin: bin}, press, origin)
}

// SeenBin is the bin a press was made on, as the page drew it when the person
// opened the button: Core's id for it (0 where it drew none), which load of it
// (bins.delta_epoch, 0 names none) and, for a bin on hold, when the hold went on.
// A press and an order name it whatever stands there by now, and Core refuses one
// that has gone, or been loaded, emptied or held anew since.
type SeenBin struct {
	ID, Epoch int64
	HoldAt    *time.Time
}

// namedBin is the bin a move names and what it asks of the bin's quality hold:
// holdBy asks for a hold (protocol.OrderRequest.QualityHoldBy) and release for
// its end (QualityRelease).
type namedBin struct {
	SeenBin
	holdBy  string
	release bool
}

// CreateHoldMoveOrder is the move that takes one bin to quality containment and asks
// Core for its hold in the same act: Core checks the bin stands on sourceNode,
// sets its hold marker attributed to heldBy and births the move in one
// transaction, or refuses all three (protocol.OrderRequest.QualityHoldBy).
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (m *Manager) CreateHoldMoveOrder(processNodeID *int64, sourceNode, deliveryNode, payloadCode string, bin SeenBin, heldBy string, origin Origin) (*orders.Order, error) {
	return m.createMoveOrder(processNodeID, 1, sourceNode, deliveryNode, payloadCode, nil, true, false, namedBin{SeenBin: bin, holdBy: heldBy}, "", origin)
}

// CreateHoldReleaseMoveOrder is CreateHoldMoveOrder's return: the move that takes
// a verified bin out of quality containment and asks Core to end its hold in the
// same act, or refuses both (protocol.OrderRequest.QualityRelease).
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (m *Manager) CreateHoldReleaseMoveOrder(processNodeID *int64, sourceNode, deliveryNode, payloadCode string, bin SeenBin, origin Origin) (*orders.Order, error) {
	return m.createMoveOrder(processNodeID, 1, sourceNode, deliveryNode, payloadCode, nil, true, false, namedBin{SeenBin: bin, release: true}, "", origin)
}

// createMoveOrder is the one body behind every move variant, so a field every
// move carries (the origin) is carried by construction.
//
// carried says payloadCode is the carrier's own and is not back-filled when
// blank. bin names the one bin the move is for, none when zero, and what it asks
// of its hold (namedBin).
// press is the press the move serves; blank reads it from processNodeID's
// claim (pressOf). counted is the move's bin, its count and the count's row,
// written after the order's row in the same transaction, under what it runs
// around it (CreateMoveOrderWithUOP); nil for none.
func (m *Manager) createMoveOrder(processNodeID *int64, quantity int64,
	sourceNode, deliveryNode, payloadCode string, counted *CountRow,
	autoConfirm, carried bool, bin namedBin, press string, origin Origin) (*orders.Order, error) {
	orderUUID := uuid.New().String()

	claim := m.resolveClaimForNode(processNodeID)
	var payloadDesc string
	if carried {
		payloadDesc = m.payloadDesc(payloadCode)
	} else {
		payloadDesc, payloadCode = m.payloadMetaOf(claim, payloadCode)
	}
	if press == "" {
		press = pressOf(claim)
	}

	req := protocol.OrderRequest{
		OrderUUID:      orderUUID,
		OrderType:      TypeMove,
		PayloadDesc:    payloadDesc,
		PayloadCode:    payloadCode,
		Quantity:       quantity,
		DeliveryNode:   deliveryNode,
		SourceNode:     sourceNode,
		ProcessNode:    press,
		OriginID:       origin.ID,
		OriginClass:    origin.Class,
		BinID:          bin.ID,
		QualityHoldBy:  bin.holdBy,
		QualityRelease: bin.release,
		Epoch:          bin.Epoch,
		HoldAt:         bin.HoldAt,
	}
	orderID, err := m.createAndQueueIn(protocol.TypeOrderRequest, counted.under(), func(tx *sql.Tx) (int64, *protocol.Envelope, error) {
		id, err := orders.Create(tx, orderUUID, TypeMove,
			processNodeID, false,
			quantity, deliveryNode, "", sourceNode, protocol.Height{}, autoConfirm, payloadCode,
			origin.ID, origin.Class)
		if err != nil {
			return 0, nil, err
		}
		if counted != nil {
			cart, count, at, err := counted.Write(tx)
			if err != nil {
				return 0, nil, fmt.Errorf("the move's count: %w", err)
			}
			bin.ID = cart
			req.BinID, req.RemainingUOP, req.LogEra, req.LogID = cart, count, at.Era, at.ID
		}
		// A move that names its bin carries it from its birth: the tile tells
		// one bin's trip from another's by it (domain Loader.TripOwed), long
		// before its delivery.
		if bin.ID != 0 {
			if err := orders.UpdateBinID(tx, id, &bin.ID); err != nil {
				log.Printf("create move order %d: record bin %d: %v", id, bin.ID, err)
			}
		}
		env, err := m.sender.build(protocol.TypeOrderRequest, &req)
		if err != nil {
			return 0, nil, fmt.Errorf("build envelope: %w", err)
		}
		return id, env, nil
	})
	if err != nil {
		return nil, fmt.Errorf("create move order: %w", err)
	}
	m.autoSubmit(orderID, orderUUID)

	m.DebugLog.Log("create: type=%s id=%d uuid=%s source=%s delivery=%s payload=%s remainingUOP=%v at=%d/%d bin=%d hold=%q release=%t press=%s origin=%s",
		TypeMove, orderID, orderUUID, sourceNode, deliveryNode, payloadCode, req.RemainingUOP, req.LogEra, req.LogID, bin.ID, bin.holdBy, bin.release, press, origin.ID)
	m.emitter.EmitOrderCreated(orderID, orderUUID, TypeMove, nil, processNodeID)
	return m.db.GetOrder(orderID)
}

// createAndQueueIn is createAndQueue for a message built inside the
// transaction from what write read or wrote there (a move's count and its
// row: createMoveOrder): write adds the row and answers it with its envelope,
// which goes into the outbox in the same tx. Both commit or neither does, as
// createAndQueue's; an envelope that will not build or marshal makes no row.
// under, when not nil, runs the transaction and nothing else
// (CountRow.Under). The drainer is woken after the commit.
// PIN: TestCreate_ARefusedMessageLeavesNoOrderCoreNeverHearsOf
func (m *Manager) createAndQueueIn(msgType string, under func(func() error) error, write func(tx *sql.Tx) (int64, *protocol.Envelope, error)) (int64, error) {
	if under == nil {
		under = func(create func() error) error { return create() }
	}
	var orderID int64
	inTx := func(tx *sql.Tx) error {
		id, env, err := write(tx)
		if err != nil {
			return err
		}
		data, err := json.Marshal(env)
		if err != nil {
			return fmt.Errorf("marshal envelope: %w", err)
		}
		if _, err := store.EnqueueOutboxIn(tx, data, env.Type); err != nil {
			return fmt.Errorf("enqueue %s: %w", env.Type, err)
		}
		orderID = id
		return nil
	}
	if err := under(func() error { return m.db.Transaction(inTx) }); err != nil {
		m.DebugLog.Log("create failed: %s: %v (no row, nothing queued)", msgType, err)
		return 0, err
	}
	storemessaging.NotifyEnqueued()
	return orderID, nil
}

// CreateComplexOrder creates a multi-step order with auto_confirm off: a
// delivery to the line, where an operator confirms it. deliveryNode is stored on
// the row. processNodeName is the dot-name of the line node the order serves
// (ComplexOrderRequest.ProcessNode, usually the claim's CoreNodeName), from
// which Core picks the line's bin; "" when there is none. origin is required
// (Origin).
func (m *Manager) CreateComplexOrder(processNodeID *int64, quantity int64, deliveryNode, processNodeName string, steps []protocol.ComplexOrderStep, origin Origin) (*orders.Order, error) {
	return m.createComplexOrder(processNodeID, quantity, deliveryNode, processNodeName, steps, false, "", "", "", namedBin{}, origin)
}

// CreateHoldComplexOrder is CreateHoldMoveOrder for a line with a light curtain:
// an order whose steps wait before they lift. Core sets the hold on the bin its
// pickup names, bin, or refuses the order (protocol.ComplexOrderRequest.QualityHoldBy).
// It is confirmed on this Edge at its delivery, as every move to containment is.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (m *Manager) CreateHoldComplexOrder(processNodeID *int64, deliveryNode, processNodeName string, steps []protocol.ComplexOrderStep, payloadCode string, bin SeenBin, heldBy string, origin Origin) (*orders.Order, error) {
	return m.createComplexOrder(processNodeID, 1, deliveryNode, processNodeName, steps, true, payloadCode, "", "", namedBin{SeenBin: bin, holdBy: heldBy}, origin)
}

// CreateComplexOrderPaired creates one leg of a swap whose two uuids were both
// minted before either create (NewOrderUUID), so each leg names its partner:
// neither leg is ever unpaired, and which is created first does not decide the
// pairing. It still decides which leg Core sees first, since the outbox drains
// in id order: that is which robot is asked for first. siblingUUID goes on the
// request, so Core pairs the legs at intake; "" for a leg with no partner.
// PIN: TestCreateComplexOrderPaired_CarriesSiblingUUID
func (m *Manager) CreateComplexOrderPaired(processNodeID *int64, quantity int64, deliveryNode, processNodeName string, steps []protocol.ComplexOrderStep, autoConfirm bool, payloadCode, siblingUUID, orderUUID string, origin Origin) (*orders.Order, error) {
	return m.createComplexOrder(processNodeID, quantity, deliveryNode, processNodeName, steps, autoConfirm, payloadCode, siblingUUID, orderUUID, namedBin{}, origin)
}

// NewOrderUUID mints an order uuid, for a caller that makes a pair and mints
// both before either create (CreateComplexOrderPaired).
func NewOrderUUID() string { return uuid.New().String() }

func (m *Manager) createComplexOrder(processNodeID *int64, quantity int64, deliveryNode, processNodeName string, steps []protocol.ComplexOrderStep, autoConfirm bool, payloadOverride, siblingUUID, presetUUID string, bin namedBin, origin Origin) (*orders.Order, error) {
	// The caller's for half of a pre-minted pair; minted here otherwise.
	orderUUID := presetUUID
	if orderUUID == "" {
		orderUUID = uuid.New().String()
	}

	stepsJSON, err := json.Marshal(steps)
	if err != nil {
		return nil, fmt.Errorf("marshal steps: %w", err)
	}

	payloadDesc, payloadCode := m.lookupPayloadMeta(processNodeID, payloadOverride)

	// The release facts are the steps' answers to what a release of this leg
	// moves (release.Facts), computed once, here, where the steps are authored.
	// A leg with no steps stores none: the release reads it as it reads any
	// order with no plan (the curtain gates its process node).
	var facts string
	if len(steps) > 0 {
		if facts, err = release.FactsFromSteps(steps, processNodeName).Encode(); err != nil {
			return nil, err
		}
	}

	// Routing comes from the claim the payload came from (lookupRouting).
	keyRoute := m.lookupRouting(processNodeID)

	env, envErr := m.sender.build(protocol.TypeComplexOrderRequest, &protocol.ComplexOrderRequest{
		OrderUUID:        orderUUID,
		PayloadCode:      payloadCode,
		PayloadDesc:      payloadDesc,
		Quantity:         quantity,
		ProcessNode:      processNodeName,
		Steps:            steps,
		SiblingOrderUUID: siblingUUID,
		KeyRoute:         keyRoute,
		OriginID:         origin.ID,
		OriginClass:      origin.Class,
		QualityHoldBy:    bin.holdBy,
		Epoch:            bin.Epoch,
	})
	orderID, err := m.createAndQueue(env, envErr, func(tx *sql.Tx) (int64, error) {
		id, err := orders.Create(tx, orderUUID, TypeComplex,
			processNodeID, false,
			quantity, deliveryNode, "", "", protocol.Height{}, autoConfirm, payloadCode,
			origin.ID, origin.Class)
		if err != nil {
			return 0, err
		}
		if len(steps) == 0 {
			err = orders.UpdateStepsJSON(tx, id, string(stepsJSON))
		} else {
			err = orders.UpdateStepsAndFacts(tx, id, string(stepsJSON), facts)
		}
		if err != nil {
			return 0, fmt.Errorf("store steps: %w", err)
		}
		return id, nil
	})
	if err != nil {
		return nil, fmt.Errorf("create complex order: %w", err)
	}
	m.autoSubmit(orderID, orderUUID)

	m.DebugLog.Log("create: type=%s id=%d uuid=%s steps=%d", TypeComplex, orderID, orderUUID, len(steps))
	m.emitter.EmitOrderCreated(orderID, orderUUID, TypeComplex, nil, processNodeID)

	return m.db.GetOrder(orderID)
}

// IngestDeclaration is a station's RELEASE FULL on a bin it counted below its
// pack, carried on the release-time ingest beside the counted Quantity
// (protocol.OrderIngestRequest.DeclaredQty, CalledBy, OrderID): Core books the
// count and then stamps the bin to Qty with a row naming who declared it. The
// zero value is no declaration, and the ingest carries none of the three keys.
type IngestDeclaration struct {
	Qty      int64  // the pack declared; 0 = none
	CalledBy string // who pressed RELEASE
	OrderID  string // the departing order's Edge UUID
}

// IngestEnvelope encodes a manifest-only ingest for a caller that writes the
// outbox row inside its own transaction: the release-time produce finalize,
// whose ledger row commits with it. No local order is minted: Core's
// manifest-only handler sends no reply to match one back, and the swap's own
// order carries the bin. An ingest never expires and never dead-letters
// (protocol.TypeOrderIngest's TTL). binID (0 = absent) names Core's bin;
// binEpoch (0 = absent) fences a late ingest to the life of the bin it
// counted; declared is the station's declaration, when there is one; at is
// the row of the station log the count was read at (zero: none).
func (m *Manager) IngestEnvelope(payloadCode, binLabel string, binID, binEpoch int64, sourceNode string, quantity int64, producedAt string, declared IngestDeclaration, at stationlog.Ref) ([]byte, string, error) {
	env, err := m.sender.build(protocol.TypeOrderIngest, &protocol.OrderIngestRequest{
		OrderUUID:   uuid.New().String(),
		BinID:       binID,
		BinEpoch:    binEpoch,
		PayloadCode: payloadCode,
		BinLabel:    binLabel,
		SourceNode:  sourceNode,
		Quantity:    quantity,
		ProducedAt:  producedAt,
		DeclaredQty: declared.Qty,
		CalledBy:    declared.CalledBy,
		OrderID:     declared.OrderID,
		LogEra:      at.Era,
		LogID:       at.ID,
	})
	if err != nil {
		return nil, "", err
	}
	data, err := json.Marshal(env)
	if err != nil {
		return nil, "", fmt.Errorf("marshal envelope: %w", err)
	}
	return data, env.Type, nil
}

// QueueIngestManifest sends the same manifest-only ingest through the
// fire-and-forget Queue path, for a caller with no transaction of its own: the
// manual ingest door (the www apiCreateIngestOrder handler). It carries no
// declaration.
func (m *Manager) QueueIngestManifest(payloadCode, binLabel string, binID, binEpoch int64, sourceNode string, quantity int64, manifest []protocol.IngestManifestItem, producedAt string) error {
	return m.sender.Queue(protocol.TypeOrderIngest, &protocol.OrderIngestRequest{
		OrderUUID:   uuid.New().String(),
		BinID:       binID,
		BinEpoch:    binEpoch,
		PayloadCode: payloadCode,
		BinLabel:    binLabel,
		SourceNode:  sourceNode,
		Quantity:    quantity,
		Manifest:    manifest,
		ProducedAt:  producedAt,
	})
}

// Origin attributes an order to the demand episode that asked for it: one
// value, not two adjacent string parameters the compiler cannot tell apart.
// It has two constructors and every create site names one: an unattributed
// create is a compile error, and the bare Origin{} literal Go still allows is
// held by a census of the engine's create sites. Its zero value reaches Core
// as an orphan. no_demand means "belongs to no demand episode by construction"
// (an API retrieve, a loader's owed outbound, a home consolidation), not
// "nobody wanted it", so the orphan bucket keeps meaning "should have had one
// and lost it". A wrong no_demand is worse than a wrong attachment: it answers
// the question and leaves the bucket for good. Unclear sites argue no_demand.
// PIN: TestOriginTotality_NoUnstatedOriginOutsideTheEpisodeHelpers
type Origin struct {
	// ID is the demand episode. Empty for a no_demand order.
	ID string
	// Class is one of protocol.OriginClass*. Empty means the value was not
	// built by a constructor: only the census's allowed files make one.
	Class string
}

// Attached is the origin of an order created to serve a demand episode.
func Attached(originID string) Origin {
	return Origin{ID: originID, Class: protocol.OriginClassAttached}
}

// NoDemand marks an order that belongs to no demand episode by construction,
// stamped at the create site where that is known, never inferred later:
// without it, origin_id IS NULL would select every opportunistic stage and
// admin action along with the lost origins.
func NoDemand() Origin {
	return Origin{Class: protocol.OriginClassNoDemand}
}

package engine

import (
	"fmt"
	"log"
	"slices"
	"strings"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/orders"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
)

// loader_retrieve_ask.go — carriers at a loader or an unloader, asked of Core.
// Core sizes and places them (protocol.AskLoaderRetrieve: dispatch.ReplenishLoader,
// the windows chosen by plan.LoaderWindows under the loader's lock, each order
// born through AdmitCoreAsk), plant-wide. The orders reach this Edge as
// projections (ApplyOrderProjection); nothing here creates one. The askers: a
// person's empty at a loader (RequestEmptyBin) and full at a consume window
// (RequestFullBin), the manual retrieve at a loader window (CreateRetrieveForAPI),
// each a press (requestAt); and, as questions with no wait, a freed window's
// empty (maybeStageLoaderEmpty) and a release's full-in (offerUnloaderFulls).

// loaderAsk is the ask for one bin at dl for payload, an empty at a loader and a
// full at an unloader, routed to member on a dedicated one, attributed to origin
// (requestAtLoader and maybeStageLoaderEmpty send it). One with no inbound source
// has Core search the plant (AnySource); the push asks nothing there. A person
// confirms a full after working it, so Core's sweep leaves it.
func loaderAsk(dl *domain.Loader, payload domain.PayloadCode, member domain.NodeID, origin orders.Origin) protocol.LoaderRetrieveRequest {
	req := protocol.LoaderRetrieveRequest{
		LoaderKey: string(dl.ID()), Direction: protocol.LoaderRetrieveEmpty, Origin: protocol.LoaderAskOperator,
		PayloadCode: string(payload), MemberNode: string(member),
		Count: 1, OriginID: origin.ID, OriginClass: origin.Class,
		AnySource: dl.InboundSource() == "",
	}
	if dl.Role() == domain.RoleConsume {
		req.Direction, req.SkipAutoConfirm = protocol.LoaderRetrieveFull, true
	}
	return req
}

// requestPlace is the place of a request: what it asks for, and the window it
// was made at. The same request made again is that press; one for another part,
// or at another window, is another. A changed count corrects it.
func requestPlace(r *protocol.LoaderRetrieveRequest) string {
	return strings.Join([]string{"request", r.LoaderKey, r.Direction, r.MemberNode, r.PayloadCode, r.SourceNode}, "|")
}

// requestsAt is where the screens say what became of the requests made at
// window (NodeBinsState.Presses), beside what they say of a press on its bin.
func requestsAt(window string) string { return "requests at " + window }

// RequestsAt is what a tile says of the last requests made at window.
func (s NodeBinsState) RequestsAt(window string) *domain.TilePress {
	return s.Presses[requestsAt(window)]
}

// manualRequests is what the manual order's form says of the last requests made
// from it, each under its window: the ones of no demand.
func (e *Engine) manualRequests() (out []domain.TilePress) {
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	for _, held := range e.asks.madeLocked() {
		if r := held.press.req; r == nil || r.OriginClass != protocol.OriginClassNoDemand {
			continue
		}
		if said, ok := held.says(); ok {
			said.Text = held.press.NodeName + ": " + said.Text
			out = append(out, said)
		}
	}
	return out
}

// requestWords is a request as the screens name it, "REQUEST" for one that does not say
// of what (placeOfAct).
func requestWords(r *protocol.LoaderRetrieveRequest) string {
	return strings.TrimSpace(strings.TrimSpace("REQUEST "+strings.ToUpper(r.Direction)) + " " + r.PayloadCode)
}

// requestAt sends a person's request at loader dl (askPress), saying what its
// screen drew there (tiles), and returns the orders Core made as adopt took them:
// the same whenever the answer comes (applyRequest). None made is a
// *LoaderRetrieveRefused.
// PIN: TestRequest_IsKeptUntilCoreAnswers
func (e *Engine) requestAt(nodeID int64, dl *domain.Loader, req protocol.LoaderRetrieveRequest, tiles []domain.TileSeen, adopt func(uuid string) *storeorders.Order) ([]*storeorders.Order, error) {
	seen, err := e.requestSaw(dl, tiles)
	if err != nil {
		return nil, err
	}
	req.Seen = seen
	a, p, err := askPress(e, nodeID, protocol.AskLoaderRetrieve, req, nil, adopt)
	switch {
	case err != nil:
		return nil, err
	case !a.OK():
		return nil, refusalOf(a)
	}
	return p.made, p.said
}

// requestSaw is dl as the screen of a request drew it: the orders coming to
// its windows and the bin at each. An order or a window that no tile of the screen
// shows is told as this station has it, since its person could not have seen it.
// One statement, and one for each order the screen drew that has ended since.
// PIN: TestLoaderRequest_NamesWhatTheScreenDrew, TestRequest_WhatNoTileShowsIsTheStations
func (e *Engine) requestSaw(dl *domain.Loader, tiles []domain.TileSeen) (*protocol.LoaderSeen, error) {
	windows := nodeIDStrings(dl.DeliveryNodes())
	coming, err := e.db.ListActiveOrdersByDeliveryNodeSet(windows)
	if err != nil {
		return nil, fmt.Errorf("read what is coming to %s: %w", dl.ID(), err)
	}
	seen := &protocol.LoaderSeen{Bins: map[string]int64{}}
	var drew []int64
	for _, t := range tiles {
		drew = append(drew, t.Orders...)
	}
	slices.Sort(drew)
	drew = slices.Compact(drew)
	for _, o := range coming {
		shown := o.ProcessNodeID != nil && slices.ContainsFunc(tiles, func(t domain.TileSeen) bool { return t.NodeID == *o.ProcessNodeID })
		if i := slices.Index(drew, o.ID); i >= 0 {
			drew = slices.Delete(drew, i, i+1)
		} else if shown {
			continue
		}
		seen.Orders = append(seen.Orders, o.UUID)
	}
	for _, id := range drew {
		if o, err := e.db.GetOrder(id); err == nil {
			seen.Orders = append(seen.Orders, o.UUID)
		}
	}
	for _, w := range windows {
		if i := slices.IndexFunc(tiles, func(t domain.TileSeen) bool { return t.Node == w && t.BinID != nil }); i >= 0 {
			seen.Bins[w] = *tiles[i].BinID
		} else if row, ok := e.copies.BinsRow(w); ok && row.State != protocol.BinsStateUnknown {
			seen.Bins[w] = row.BinID
		}
	}
	return seen, nil
}

// applyRequest is the applier of a request at a loader: the orders Core made
// are taken as its tap takes them, whenever the answer comes, and none made is
// a refusal with Core's reason. One read back at boot has no tap: the order is
// the window's own (trackAskedOrder), and the manual order's is left as
// projected.
// PIN: TestRequest_IsReadBackAtBoot
func applyRequest(e *Engine, a *protocol.EdgeAnswer, _ *seatAsk, p *press) {
	if p == nil || !a.OK() {
		return
	}
	res, err := askInto[protocol.LoaderRetrieveResponse](a)
	if err != nil {
		p.said = err
		return
	}
	if len(res.Created) == 0 {
		carrier := "full"
		if p.req.Direction == protocol.LoaderRetrieveEmpty {
			carrier = "empty"
		}
		p.said = &LoaderRetrieveRefused{Sentence: noneOrderedSentence(p.NodeName, carrier, res), Why: heldWhy(res)}
		return
	}
	adopt := p.adopt
	if adopt == nil {
		if p.req.OriginClass == protocol.OriginClassNoDemand {
			return
		}
		at, err := whereTapped(e, p)
		if err != nil {
			p.said = fmt.Errorf("Core ordered it, and the station has no node for %s: %w", p.NodeName, err)
			return
		}
		adopt = func(uuid string) *storeorders.Order {
			return e.trackAskedOrder(at.node.ID, at.node, uuid, p.req.Direction == protocol.LoaderRetrieveEmpty)
		}
	}
	for _, uuid := range res.Created {
		p.made = append(p.made, adopt(uuid))
	}
}

// noneOrderedSentence is a person's answer when Core made none of what they
// asked for (an empty or a full): why, from Core's Skipped, or each window
// Core did not order to with its cause (heldWhy).
func noneOrderedSentence(node, carrier string, res *protocol.LoaderRetrieveResponse) string {
	return fmt.Sprintf("node %s: no %s ordered — %s", node, carrier, heldWhy(res))
}

// trackAskedOrder makes the order Core made for a tap at nodeID the node's:
// tracked at the node and, while it lives, its runtime's active order (an
// answer heard late can name one that has ended). The projection guesses
// the window it delivers to, and on a shared loader that can be a sibling's;
// the order is the node that asked, as an Edge-made one was, and a later
// projection keeps a stored node (UpsertProjection). Made on Core and not yet
// projected here: the board shows it when the projection lands.
// PIN: TestTrackAskedOrder_AnEndedOrderIsNotTheNodesNext
func (e *Engine) trackAskedOrder(nodeID int64, node *processes.Node, uuid string, retrieveEmpty bool) *storeorders.Order {
	order, gerr := e.db.GetOrderByUUID(uuid)
	if gerr != nil || order == nil {
		log.Printf("bin_ops: node %s: order %s made on Core, not yet projected: %v", node.Name, uuid, gerr)
		return &storeorders.Order{UUID: uuid, ProcessNodeID: &nodeID, RetrieveEmpty: retrieveEmpty}
	}
	if order.ProcessNodeID == nil || *order.ProcessNodeID != nodeID {
		if uerr := e.db.UpdateOrderProcessNode(order.ID, &nodeID); uerr != nil {
			log.Printf("bin_ops: track order %s at node %d: %v", order.UUID, nodeID, uerr)
		} else {
			order.ProcessNodeID = &nodeID
		}
	}
	if order.Status.IsTerminal() {
		return order
	}
	if uerr := e.db.SetProcessNodeRuntimeActiveOrder(nodeID, &order.ID); uerr != nil {
		log.Printf("bin_ops: update runtime orders for node %d: %v", nodeID, uerr)
	}
	return order
}

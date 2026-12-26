package engine

import (
	"fmt"
	"log"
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

// loaderEmptiesAsk is the ask for one empty at dl for payload, routed to member
// on a dedicated loader, attributed to origin (RequestEmptyBin and
// maybeStageLoaderEmpty send it). A loader with no inbound source has Core search
// the plant for any compatible empty (AnySource); the push asks nothing there.
func loaderEmptiesAsk(dl *domain.Loader, payload domain.PayloadCode, member domain.NodeID, origin orders.Origin) protocol.LoaderRetrieveRequest {
	return protocol.LoaderRetrieveRequest{
		LoaderKey: string(dl.ID()), Direction: protocol.LoaderRetrieveEmpty, Origin: protocol.LoaderAskOperator,
		PayloadCode: string(payload), MemberNode: string(member),
		Count: 1, OriginID: origin.ID, OriginClass: origin.Class,
		AnySource: dl.InboundSource() == "",
	}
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
	for _, held := range e.lastPressesLocked() {
		if r := held.press.req; r == nil || r.OriginClass != protocol.OriginClassNoDemand {
			continue
		}
		if said, ok := e.pressSays(held); ok {
			said.Text = held.press.NodeName + ": " + said.Text
			out = append(out, said)
		}
	}
	return out
}

// requestWords is a request as the screens name it.
func requestWords(r *protocol.LoaderRetrieveRequest) string {
	words := "REQUEST FULL"
	if r.Direction == protocol.LoaderRetrieveEmpty {
		words = "REQUEST EMPTY"
	}
	return strings.TrimSpace(words + " " + r.PayloadCode)
}

// requestAt sends a person's request at loader dl (askPress), saying what this
// station sees there now, and returns the orders Core made as adopt took them:
// the same whenever the answer comes (applyRequest). None made is a
// *LoaderRetrieveRefused.
// PIN: TestRequest_IsKeptUntilCoreAnswers
func (e *Engine) requestAt(nodeID int64, dl *domain.Loader, req protocol.LoaderRetrieveRequest, adopt func(uuid string) *storeorders.Order) ([]*storeorders.Order, error) {
	seen, err := e.requestSaw(dl, &req)
	if err != nil {
		return nil, err
	}
	req.Seen = seen
	a, p, err := e.askPress(nodeID, protocol.AskLoaderRetrieve, req, adopt)
	switch {
	case err != nil:
		return nil, err
	case !a.OK():
		return nil, refusalOf(a)
	}
	return p.made, p.said
}

// requestSaw is dl as this station sees it, for the request req (one statement):
// the orders coming to its windows, the bin at each window the copy has a row
// for, and the carriers its other requests of the kind still wait for. A full's
// are the ones of its part.
func (e *Engine) requestSaw(dl *domain.Loader, req *protocol.LoaderRetrieveRequest) (*protocol.LoaderSeen, error) {
	windows := nodeIDStrings(dl.DeliveryNodes())
	coming, err := e.db.ListActiveOrdersByDeliveryNodeSet(windows)
	if err != nil {
		return nil, fmt.Errorf("read what is coming to %s: %w", dl.ID(), err)
	}
	seen := &protocol.LoaderSeen{Bins: map[string]int64{}}
	for _, o := range coming {
		seen.Orders = append(seen.Orders, o.UUID)
	}
	for _, w := range windows {
		if row, ok := e.copies.BinsRow(w); ok && row.State != protocol.BinsStateUnknown {
			seen.Bins[w] = row.BinID
		}
	}
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	for place, held := range e.asks.presses {
		r := held.press.req
		if r == nil || held.press.answered || place == requestPlace(req) || r.LoaderKey != req.LoaderKey || r.Direction != req.Direction ||
			(r.Direction == protocol.LoaderRetrieveFull && r.PayloadCode != req.PayloadCode) {
			continue
		}
		seen.Ahead += r.Count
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
		at, err := e.whereTapped(p)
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

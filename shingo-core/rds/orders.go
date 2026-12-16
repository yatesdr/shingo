package rds

import (
	"fmt"

	"shingocore/fleet"
)

// CreateOrder creates a multi-block order.
func (c *Client) CreateOrder(req *SetOrderRequest) error {
	var resp Response
	if err := c.post("/setOrder", req, &resp); err != nil {
		return err
	}
	return checkResponse(&resp)
}

// TerminateOrder terminates one or more RDS orders.
func (c *Client) TerminateOrder(req *TerminateRequest) error {
	var resp Response
	if err := c.post("/terminate", req, &resp); err != nil {
		return err
	}
	return checkResponse(&resp)
}

// GetOrderDetails retrieves details for a single order by ID. RDS answering
// code 0 with no order in the data, its shape for an order it does not hold,
// is fleet.ErrNoSuchOrder (noSuchOrderError), not a failed read.
// PIN: TestGetVendorOrderDetail_NoSuchOrderIsItsOwnAnswer
func (c *Client) GetOrderDetails(id string) (*OrderDetail, error) {
	var resp OrderDetailsResponse
	if err := c.get(fmt.Sprintf("/orderDetails/%s", id), &resp); err != nil {
		return nil, err
	}
	if err := checkResponse(&resp.Response); err != nil {
		return nil, err
	}
	if resp.Detail.ID == "" {
		c.dbg("!! orderDetails/%s returned code=0 but no order ID in response", id)
		return nil, noSuchOrderError{id: id}
	}
	return &resp.Detail, nil
}

// noSuchOrderError is RDS holding no such order: fleet.ErrNoSuchOrder, with
// the text this read has always given.
type noSuchOrderError struct{ id string }

func (e noSuchOrderError) Error() string { return fmt.Sprintf("order %s: empty response data", e.id) }
func (e noSuchOrderError) Unwrap() error { return fleet.ErrNoSuchOrder }

// SetPriority changes the priority of a pending order.
func (c *Client) SetPriority(id string, priority int) error {
	var resp Response
	if err := c.post("/setPriority", &SetPriorityRequest{ID: id, Priority: priority}, &resp); err != nil {
		return err
	}
	return checkResponse(&resp)
}

// AddBlocks appends blocks to an existing incremental order.
// vehicle pins the order to a specific robot; empty string lets RDS choose.
func (c *Client) AddBlocks(id string, blocks []Block, complete bool, vehicle ...string) error {
	var v string
	if len(vehicle) > 0 {
		v = vehicle[0]
	}
	var resp Response
	if err := c.post("/addBlocks", &AddBlocksRequest{ID: id, Blocks: blocks, Complete: complete, Vehicle: v}, &resp); err != nil {
		return err
	}
	return checkResponse(&resp)
}

// MarkComplete marks an incremental order complete with no further blocks
// (POST /markComplete, {"id": …}). The way an open order ends when its work
// is done but RDS holds it open: an empty /addBlocks with complete:true is
// not the same verb — RDS keeps the order open across it, and a hold order
// released that way left the robot standing on its sg-maint mission.
func (c *Client) MarkComplete(id string) error {
	var resp Response
	if err := c.post("/markComplete", &map[string]string{"id": id}, &resp); err != nil {
		return err
	}
	return checkResponse(&resp)
}

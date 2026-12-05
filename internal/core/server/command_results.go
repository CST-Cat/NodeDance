package server

import (
	"context"
	"net/http"
	"time"

	"github.com/CST-Cat/NodeDance/internal/protocol"
)

const (
	commandResultReadWindow = 5 * time.Second
	commandReceiptWait      = 25 * time.Millisecond
)

type commandResultSlot struct {
	id, digest string
	retained   bool
	result     *protocol.CommandJob
	readUntil  time.Time
	ready      chan struct{}
}

func (slot *commandResultSlot) notify() {
	if slot.ready != nil {
		close(slot.ready)
		slot.ready = nil
	}
}

type commandResultWindow struct {
	slots [8]commandResultSlot
	next  int
}

func (window *commandResultWindow) find(id string) *commandResultSlot {
	if window != nil {
		for index := range window.slots {
			if window.slots[index].id == id {
				return &window.slots[index]
			}
		}
	}
	return nil
}

func (s *Server) sendCommand(ctx context.Context, c *agentConnection, req protocol.HostRequest, retained bool) (protocol.HostResponse, bool, error) {
	if c != nil && c.capabilityEnabled(protocol.CapabilityCommandQueue) {
		c.hostMu.Lock()
		if c.hostResults == nil {
			c.hostResults = new(commandResultWindow)
		}
		window := c.hostResults
		if slot := window.find(req.JobID); slot == nil {
			next := &window.slots[window.next]
			next.notify()
			*next = commandResultSlot{id: req.JobID, digest: req.RequestHash, retained: retained}
			window.next = (window.next + 1) % len(window.slots)
		} else if slot.digest == req.RequestHash {
			slot.retained = slot.retained || retained
		}
		c.hostMu.Unlock()
	}
	return s.sendAgentHost(ctx, c, req)
}

type retainedCommandResult struct {
	node, agent string
	job         *protocol.CommandJob
}

func (s *Server) acceptCommandResult(c *agentConnection, requestID string, response protocol.HostResponse) {
	result := response.Job
	if response.Status != http.StatusOK || response.Error != "" || !result.CanNotify() || requestID != result.ID || !c.capabilityEnabled(protocol.CapabilityCommandQueue) || c.ctx.Err() != nil {
		return
	}
	c.hostMu.Lock()
	defer c.hostMu.Unlock()
	slot := c.hostResults.find(requestID)
	if slot == nil || slot.digest != result.RequestHash || slot.result != nil {
		return
	}
	slot.notify()
	if slot.retained {
		select {
		case s.commandQueueResults <- retainedCommandResult{node: c.nodeID, agent: c.agentID, job: result}:
		default:
		}
		*slot = commandResultSlot{}
		return
	}
	slot.result = result
	slot.readUntil = s.now().Add(commandResultReadWindow)
}

func (s *Server) commandReceipt(ctx context.Context, c *agentConnection, id, digest string, wait bool) *protocol.CommandJob {
	waited := false
	for {
		c.hostMu.Lock()
		slot := c.hostResults.find(id)
		if slot == nil || slot.digest != digest || slot.retained {
			c.hostMu.Unlock()
			return nil
		}
		if result, expires := slot.result, slot.readUntil; result != nil {
			if wait {
				*slot = commandResultSlot{}
			}
			c.hostMu.Unlock()
			if s.now().Before(expires) {
				return result
			}
			return nil
		}
		if !wait || waited {
			c.hostMu.Unlock()
			return nil
		}
		if slot.ready == nil {
			slot.ready = make(chan struct{})
		}
		ready := slot.ready
		c.hostMu.Unlock()
		waited = true
		timer := time.NewTimer(commandReceiptWait)
		select {
		case <-ready:
			timer.Stop()
		case <-timer.C:
			return nil
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-c.ctx.Done():
			timer.Stop()
			return nil
		}
	}
}

func (c *agentConnection) expireCommandResults(now time.Time) {
	c.hostMu.Lock()
	defer c.hostMu.Unlock()
	if c.hostResults != nil {
		for i, entry := range c.hostResults.slots {
			if entry.result != nil && !now.Before(entry.readUntil) {
				c.hostResults.slots[i] = commandResultSlot{}
			}
		}
	}
}

func (c *agentConnection) takeCommandResult(id string, now time.Time) *protocol.CommandJob {
	c.hostMu.Lock()
	defer c.hostMu.Unlock()
	slot := c.hostResults.find(id)
	if slot == nil || slot.result == nil || slot.retained {
		return nil
	}
	result, expires := slot.result, slot.readUntil
	*slot = commandResultSlot{}
	if now.Before(expires) {
		return result
	}
	return nil
}

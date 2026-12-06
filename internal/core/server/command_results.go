package server

import (
	"context"
	"net/http"
	"time"

	"github.com/CST-Cat/NodeDance/internal/protocol"
)

const commandResultReadWindow = 5 * time.Second

type commandResultKey struct {
	id, digest string
}

type commandResultSlot struct {
	commandResultKey
	result    *protocol.CommandJob
	readUntil time.Time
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
		key := commandResultKey{id: req.JobID, digest: req.RequestHash}
		if retained {
			c.hostRetainedResult = key
		} else {
			if c.hostResults == nil {
				c.hostResults = new(commandResultWindow)
			}
			window := c.hostResults
			if window.find(req.JobID) == nil {
				window.slots[window.next] = commandResultSlot{commandResultKey: key}
				window.next = (window.next + 1) % len(window.slots)
			}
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
	if c.hostRetainedResult == (commandResultKey{id: requestID, digest: result.RequestHash}) {
		select {
		case s.commandQueueResults <- retainedCommandResult{node: c.nodeID, agent: c.agentID, job: result}:
		default:
		}
		c.hostRetainedResult = commandResultKey{}
		return
	}
	slot := c.hostResults.find(requestID)
	if slot == nil || slot.digest != result.RequestHash || slot.result != nil {
		return
	}
	slot.result = result
	slot.readUntil = s.now().Add(commandResultReadWindow)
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

func (c *agentConnection) commandResult(id, digest string, now time.Time, consume bool) *protocol.CommandJob {
	c.hostMu.Lock()
	defer c.hostMu.Unlock()
	slot := c.hostResults.find(id)
	if slot == nil || slot.result == nil || digest != "" && digest != slot.digest {
		return nil
	}
	result := slot.result
	if !now.Before(slot.readUntil) {
		result = nil
	}
	if consume || result == nil {
		*slot = commandResultSlot{}
	}
	return result
}

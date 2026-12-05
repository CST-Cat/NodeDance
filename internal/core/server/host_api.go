package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/CST-Cat/NodeDance/internal/core/audit"
	"github.com/CST-Cat/NodeDance/internal/core/dashboard"
	"github.com/CST-Cat/NodeDance/internal/protocol"
	"github.com/CST-Cat/NodeDance/internal/sshconnection"
)

func (s *Server) agentHost(ctx context.Context, nodeID string, req protocol.HostRequest) (protocol.HostResponse, error) {
	response, _, err := s.sendAgentHost(ctx, s.agentConnectionForNode(nodeID), req)
	return response, err
}

func (s *Server) sendAgentHost(ctx context.Context, c *agentConnection, req protocol.HostRequest) (protocol.HostResponse, bool, error) {
	if c == nil || !c.capabilityEnabled(protocol.CapabilityHost) || c.ctx.Err() != nil {
		return protocol.HostResponse{}, false, errors.New("Agent host control unavailable")
	}
	if req.Action == "commands.get" {
		if result := c.takeCommandResult(req.JobID, s.now()); result != nil {
			return protocol.HostResponse{Status: http.StatusOK, Job: result}, false, nil
		}
	}
	if req.Action == "commands.queue-submit" {
		select {
		case c.hostSubmissions <- struct{}{}:
			defer func() { <-c.hostSubmissions }()
		case <-ctx.Done():
			return protocol.HostResponse{}, false, ctx.Err()
		case <-c.ctx.Done():
			return protocol.HostResponse{}, false, c.ctx.Err()
		}
	}
	select {
	case c.hostSlots <- struct{}{}:
		defer func() { <-c.hostSlots }()
	case <-ctx.Done():
		return protocol.HostResponse{}, false, ctx.Err()
	case <-c.ctx.Done():
		return protocol.HostResponse{}, false, c.ctx.Err()
	}
	id, err := newContainerStreamRequestID()
	if err != nil {
		return protocol.HostResponse{}, false, err
	}
	waiter := make(chan protocol.HostResponse, 1)
	c.hostMu.Lock()
	if c.hostWaiters == nil {
		c.hostWaiters = map[string]chan protocol.HostResponse{}
	}
	c.hostWaiters[id] = waiter
	c.hostMu.Unlock()
	defer func() { c.hostMu.Lock(); delete(c.hostWaiters, id); c.hostMu.Unlock() }()
	data, _ := json.Marshal(req)
	if err := ctx.Err(); err != nil {
		return protocol.HostResponse{}, false, err
	}
	select {
	case c.commands <- protocol.Envelope{Version: protocol.CurrentVersion, Type: protocol.TypeHostRequest, Generation: c.generation, RequestID: id, Payload: data}:
	case <-ctx.Done():
		return protocol.HostResponse{}, false, ctx.Err()
	case <-c.ctx.Done():
		return protocol.HostResponse{}, false, c.ctx.Err()
	}
	select {
	case response := <-waiter:
		if req.Action == "commands.cleanup" && response.Status == http.StatusOK {
			c.hostMu.Lock()
			if c.hostResults != nil {
				for i := range c.hostResults.slots {
					c.hostResults.slots[i].notify()
				}
			}
			c.hostResults = nil
			c.hostMu.Unlock()
		}
		return response, true, nil
	case <-ctx.Done():
		return protocol.HostResponse{}, true, ctx.Err()
	case <-c.ctx.Done():
		return protocol.HostResponse{}, true, errors.New("Agent disconnected; retry with the same idempotency key")
	}
}
func (s *Server) handleHostResponse(c *agentConnection, e protocol.Envelope) error {
	if !c.capabilityNegotiated(protocol.CapabilityHost) || e.Generation != c.generation || e.Sequence != 0 || e.RequestID == "" || len(e.Payload) > protocol.MaxMessageBytes {
		return errors.New("invalid host response")
	}
	var response protocol.HostResponse
	if decodeAgentPayloadLimit(e.Payload, &response, protocol.MaxMessageBytes) != nil || response.Status < 200 || response.Status > 599 {
		return errors.New("invalid host response payload")
	}
	c.hostMu.Lock()
	waiter := c.hostWaiters[e.RequestID]
	c.hostMu.Unlock()
	if waiter != nil {
		select {
		case waiter <- response:
		default:
		}
	} else if len(e.RequestID) == 64 {
		s.acceptCommandResult(c, e.RequestID, response)
	}
	return nil
}
func (s *Server) handleHostAPI(w http.ResponseWriter, r *http.Request, current *session) bool {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/nodes/"), "/")
	if !strings.HasPrefix(r.URL.Path, "/api/v1/nodes/") || len(parts) < 2 || (parts[1] != "agent-settings" && parts[1] != "diagnostics" && parts[1] != "commands") {
		return false
	}
	if !validUUID(parts[0]) || len(parts) > 3 {
		http.NotFound(w, r)
		return true
	}
	req := protocol.HostRequest{}
	switch parts[1] {
	case "agent-settings":
		if len(parts) != 2 {
			http.NotFound(w, r)
			return true
		}
		if r.Method == "GET" {
			req.Action = "settings.get"
		} else if r.Method == "PUT" {
			req.Action = "settings.put"
			var settings protocol.AgentSettings
			if !decodeJSON(w, r, &settings) {
				return true
			}
			if err := protocol.ValidateAgentSettings(settings); err != nil {
				http.Error(w, err.Error(), 400)
				return true
			}
			req.Settings = &settings
		} else {
			http.Error(w, "method not allowed", 405)
			return true
		}
	case "diagnostics":
		if len(parts) != 2 || r.Method != "GET" {
			http.Error(w, "method not allowed", 405)
			return true
		}
		req.Action = "diagnostics"
	case "commands":
		if len(parts) == 3 && parts[2] == "cleanup" && r.Method == http.MethodPost {
			req.Action = "commands.cleanup"
		} else {
			s.handleCommands(w, r, current, parts[0], parts[2:])
			return true
		}
	}
	if r.Method != "GET" {
		event := audit.Event{OccurredAt: s.now(), Action: req.Action, Outcome: "accepted", ActorID: requestActor(r), Target: audit.Target{Kind: audit.TargetNode, ID: parts[0]}, RemoteAddr: current.RemoteAddr}
		if err := audit.Record(r.Context(), s.store.DB, event); err != nil {
			http.Error(w, "cannot record host request", 500)
			return true
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if ctx.Err() != nil {
		return true
	}
	result, err := s.agentHost(ctx, parts[0], req)
	if err == nil && result.Error == "" && req.Action == "diagnostics" && result.SSH != nil {
		resolved, e := s.resolveNodeSSH(ctx, parts[0], *result.SSH)
		if e != nil {
			http.Error(w, "invalid SSH discovery response", 502)
			return true
		}
		result.SSH = &resolved
	}
	writeHostResponse(w, result, err)
	return true
}

func writeHostResponse(w http.ResponseWriter, response protocol.HostResponse, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if response.Error != "" {
		if response.Status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "1")
		}
		http.Error(w, response.Error, response.Status)
		return
	}
	writeJSON(w, response.Status, response)
}

func (s *Server) resolveNodeSSH(ctx context.Context, node string, info sshconnection.Info) (sshconnection.Info, error) {
	preferences, e := (dashboard.Repository{DB: s.store.DB, Now: s.now}).List(ctx, node)
	if e != nil {
		return sshconnection.Info{}, e
	}
	var host, user string
	var port int
	for _, pref := range preferences {
		if pref.TargetKind == "node" && pref.Identity == dashboard.NodeIdentity(node) {
			host, user, port = pref.SSHHost, pref.SSHUser, pref.SSHPort
		}
	}
	return sshconnection.Resolve(info, host, user, port)
}

package server

import (
	"net/http"
	"strings"
)

const maxConcurrentAgentRequests = 64
const maxConcurrentAgentChannels = 1024
const httpAgentChannelPath = "/api/v1/agents/channel"

func isAgentChannelPath(path string) bool {
	return path == "/ws/v1/agent" || path == httpAgentChannelPath || strings.HasPrefix(path, httpAgentChannelPath+"/")
}

func takeRequestSlot(w http.ResponseWriter, slots chan struct{}, message string) bool {
	select {
	case slots <- struct{}{}:
		return true
	default:
		w.Header().Set("Retry-After", "1")
		w.Header().Set("Connection", "close")
		http.Error(w, message, http.StatusServiceUnavailable)
		return false
	}
}

func (s *Server) admitAgentRequest(w http.ResponseWriter) func() {
	if !takeRequestSlot(w, s.agentRequestSlots, "Agent request capacity reached") {
		return nil
	}
	held := true
	return func() {
		if held {
			held = false
			<-s.agentRequestSlots
		}
	}
}

func (s *Server) admitAgentChannel(w http.ResponseWriter) bool {
	if !takeRequestSlot(w, s.agentChannelSlots, "Agent channel capacity reached") {
		return false
	}
	s.agentLifecycleMu.Lock()
	if s.agentClosing {
		s.agentLifecycleMu.Unlock()
		<-s.agentChannelSlots
		http.Error(w, "Core is shutting down", http.StatusServiceUnavailable)
		return false
	}
	s.agentWait.Add(1)
	s.agentLifecycleMu.Unlock()
	return true
}

func (s *Server) releaseAgentChannel() {
	<-s.agentChannelSlots
	s.agentWait.Done()
}

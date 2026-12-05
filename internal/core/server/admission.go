package server

import (
	"container/list"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const maxConcurrentAgentRequests = 64
const maxConcurrentAgentChannels = 1024
const httpAgentChannelPath = "/api/v1/agents/channel"
const commandResultWait = 75 * time.Millisecond
const commandSubmissionWait = 125 * time.Millisecond

type managementRequestKind uint8

const (
	managementRequest managementRequestKind = iota
	commandObservation
	commandResult
	commandSubmission
)

type commandWaiter struct {
	ready    chan struct{}
	admitted bool
}

type managementAdmission struct {
	mu              sync.Mutex
	active          int
	commands        int
	submissions     int
	limit           int
	commandLimit    int
	submissionLimit int
	waiting         [2]list.List
	drains          chan struct{}
}

func newManagementAdmission(limit int) *managementAdmission {
	return &managementAdmission{
		limit: limit, commandLimit: max(1, limit*15/16), submissionLimit: max(1, limit*3/4),
		drains: make(chan struct{}, 8),
	}
}

func managementKind(method, operation string) managementRequestKind {
	if !strings.HasPrefix(operation, "commands.") || method == http.MethodDelete {
		return managementRequest
	}
	if method == http.MethodPost {
		return commandSubmission
	}
	switch operation {
	case "commands.get", "commands.batch-status":
		return commandResult
	}
	return commandObservation
}

func (a *managementAdmission) acquire(r *http.Request, kind managementRequestKind) string {
	a.mu.Lock()
	message := a.unavailable(kind)
	if message == "" {
		a.start(kind)
		a.mu.Unlock()
		return ""
	}
	var wait time.Duration
	switch {
	case kind == commandResult && (r.Body == nil || r.Body == http.NoBody):
		wait = commandResultWait
	case kind == commandSubmission:
		wait = commandSubmissionWait
	}
	if wait == 0 {
		a.mu.Unlock()
		return message
	}
	queue := &a.waiting[kind-commandResult]
	if queue.Len() >= max(1, a.limit/4) {
		a.mu.Unlock()
		return message
	}
	waiter := &commandWaiter{ready: make(chan struct{})}
	position := queue.PushBack(waiter)
	a.mu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-waiter.ready:
		return ""
	case <-r.Context().Done():
	case <-timer.C:
	}
	a.mu.Lock()
	admitted := waiter.admitted
	if !admitted {
		queue.Remove(position)
	}
	a.mu.Unlock()
	if admitted {
		a.release(kind)
	}
	return message
}

func (a *managementAdmission) unavailable(kind managementRequestKind) string {
	switch {
	case kind == commandSubmission && a.submissions == a.submissionLimit:
		return "Core command submission capacity reached"
	case kind >= commandObservation && a.commands == a.commandLimit:
		return "Core command capacity reached"
	case a.active == a.limit:
		return "Core request capacity reached"
	}
	return ""
}

func (a *managementAdmission) start(kind managementRequestKind) {
	a.active++
	if kind >= commandObservation {
		a.commands++
	}
	if kind == commandSubmission {
		a.submissions++
	}
}

func (a *managementAdmission) release(kind managementRequestKind) {
	a.mu.Lock()
	a.active--
	if kind >= commandObservation {
		a.commands--
	}
	if kind == commandSubmission {
		a.submissions--
	}
	for next := commandResult; next <= commandSubmission; next++ {
		queue := &a.waiting[next-commandResult]
		if first := queue.Front(); first != nil && a.unavailable(next) == "" {
			waiter := queue.Remove(first).(*commandWaiter)
			a.start(next)
			waiter.admitted = true
			close(waiter.ready)
			break
		}
	}
	a.mu.Unlock()
}

func (a *managementAdmission) reject(w http.ResponseWriter, r *http.Request, kind managementRequestKind, message string) {
	if r.Body != nil && r.Body != http.NoBody && !a.drainRejectedBody(w, r, kind) {
		w.Header().Set("Connection", "close")
	}
	w.Header().Set("Retry-After", "1")
	http.Error(w, message, http.StatusServiceUnavailable)
}

func (a *managementAdmission) drainRejectedBody(w http.ResponseWriter, r *http.Request, kind managementRequestKind) bool {
	if kind != commandSubmission || !smallCommandBody(r) {
		return false
	}
	select {
	case a.drains <- struct{}{}:
	default:
		return false
	}
	defer func() { <-a.drains }()
	if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(2 * time.Millisecond)); err != nil {
		return false
	}
	_, err := io.CopyN(io.Discard, r.Body, r.ContentLength)
	return err == nil
}

func smallCommandBody(r *http.Request) bool {
	return r.ContentLength > 0 && r.ContentLength <= 2048 && !r.Close && r.Header.Get("Expect") == ""
}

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

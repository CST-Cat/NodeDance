package server

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/CST-Cat/NodeDance/internal/core/audit"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/CST-Cat/NodeDance/internal/protocol"
	"github.com/CST-Cat/NodeDance/internal/update"
)

func (s *Server) handleUpdates(w http.ResponseWriter, r *http.Request) {
	action := strings.TrimPrefix(r.URL.Path, "/api/v1/updates/")
	if action == "settings" {
		s.handleUpdateBackupSettings(w, r)
		return
	}
	method := http.MethodGet
	if action == "apply" || action == "rollback" || action == "delete-backup" {
		method = http.MethodPost
	}
	if action != "check" && action != "apply" && action != "status" && action != "rollback" && action != "release" && action != "delete-backup" {
		http.NotFound(w, r)
		return
	}
	if r.Method != method {
		http.Error(w, "method not allowed", 405)
		return
	}
	request := update.Request{Component: r.URL.Query().Get("component"), NodeID: r.URL.Query().Get("nodeId"), Version: r.URL.Query().Get("version"), JobID: r.URL.Query().Get("jobId")}
	if method == http.MethodPost {
		raw, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 65536))
		if err := update.Decode(raw, &request); err != nil || readErr != nil {
			http.Error(w, "invalid update request", 400)
			return
		}
	}
	if err := update.Validate(request); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if action == "release" {
		if request.NodeID != "" || request.JobID != "" {
			http.Error(w, "release metadata does not accept a runtime target", 400)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		release, err := update.NewGitHub().Release(ctx, request.Component, request.Version)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		writeJSON(w, 200, release)
		return
	}
	if request.Component == "core" && request.NodeID != "" || request.Component == "agent" && request.NodeID == "" {
		http.Error(w, "agent updates require nodeId; Core updates must omit it", 400)
		return
	}
	if method == http.MethodPost {
		if !request.Confirm || len(r.Header.Get("Idempotency-Key")) < 8 || len(r.Header.Get("Idempotency-Key")) > 128 {
			http.Error(w, "confirmation and Idempotency-Key are required", 400)
			return
		}
		if err := audit.Record(r.Context(), s.store.DB, audit.Event{OccurredAt: s.now(), Action: "update_" + strings.ReplaceAll(action, "-", "_"), Outcome: "accepted", ActorID: requestActor(r)}); err != nil {
			http.Error(w, "cannot record update request", 500)
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	rpc := update.RPC{Action: action, Request: request, IdempotencyKey: r.Header.Get("Idempotency-Key")}
	var response update.Response
	var err error
	if request.Component == "core" {
		response, err = s.invokeUpdate(ctx, rpc)
	} else {
		response, err = s.agentUpdate(ctx, request.NodeID, rpc)
	}
	if err != nil {
		http.Error(w, err.Error(), 503)
		return
	}
	if response.Error != "" {
		http.Error(w, response.Error, response.Status)
		return
	}
	if response.Status < 200 || response.Status > 299 || !json.Valid(response.Data) {
		http.Error(w, "invalid update controller response", 502)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(response.Status)
	_, _ = w.Write(response.Data)
}

func (s *Server) handleAgentBackupSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if _, ok := s.authenticatedAgent(w, r); ok {
		s.writeUpdateBackupSettings(w)
	}
}

func (s *Server) writeUpdateBackupSettings(w http.ResponseWriter) {
	settings, err := update.ReadBackupSettings(s.dataDir)
	if err != nil {
		http.Error(w, "update backup settings unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, settings)
}

func (s *Server) handleUpdateBackupSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.writeUpdateBackupSettings(w)
	case http.MethodPut:
		var settings update.BackupSettings
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		if err != nil || update.Decode(raw, &settings) != nil || settings.RetainedVersions == 0 {
			http.Error(w, update.ErrInvalidBackupSettings.Error(), http.StatusBadRequest)
			return
		}
		if err := audit.Record(r.Context(), s.store.DB, audit.Event{OccurredAt: s.now(), Action: "update_backup_settings", Outcome: "accepted", ActorID: requestActor(r)}); err != nil {
			http.Error(w, "cannot record update backup settings", http.StatusInternalServerError)
			return
		}
		if err := update.SaveBackupSettings(s.dataDir, settings); err != nil {
			http.Error(w, "cannot save update backup settings", http.StatusInternalServerError)
			return
		}
		select {
		case s.updateBackupChanges <- struct{}{}:
		default:
		}
		writeJSON(w, http.StatusOK, settings)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) runUpdateBackupRetention() {
	retry := time.NewTimer(0)
	defer retry.Stop()
	for {
		select {
		case <-s.agentContext.Done():
			return
		case <-retry.C:
		case <-s.updateBackupChanges:
			retry.Stop()
		}
		if err := update.ReconcileBackups(s.agentContext, "core", s.dataDir); err != nil && s.agentContext.Err() == nil {
			log.Printf("Core update backup maintenance: %v", err)
			retry.Reset(time.Minute)
		}
	}
}
func (s *Server) agentUpdate(ctx context.Context, nodeID string, rpc update.RPC) (update.Response, error) {
	connection := s.agentConnectionForNode(nodeID)
	if connection == nil {
		return update.Response{}, errors.New("Agent is offline")
	}
	id, err := newContainerStreamRequestID()
	if err != nil {
		return update.Response{}, err
	}
	waiter := make(chan update.Response, 1)
	connection.updateMu.Lock()
	if connection.updateWaiters == nil {
		connection.updateWaiters = make(map[string]chan update.Response)
	}
	if len(connection.updateWaiters) >= 8 {
		connection.updateMu.Unlock()
		return update.Response{}, errors.New("Agent update request limit reached")
	}
	connection.updateWaiters[id] = waiter
	connection.updateMu.Unlock()
	defer func() { connection.updateMu.Lock(); delete(connection.updateWaiters, id); connection.updateMu.Unlock() }()
	payload, _ := json.Marshal(rpc)
	if !s.enqueueContainerStream(connection, protocol.Envelope{Version: protocol.CurrentVersion, Type: protocol.TypeUpdateRequest, Generation: connection.generation, RequestID: id, Payload: payload}) {
		return update.Response{}, errors.New("Agent update channel is busy")
	}
	select {
	case result := <-waiter:
		return result, nil
	case <-ctx.Done():
		return update.Response{}, ctx.Err()
	case <-connection.ctx.Done():
		return update.Response{}, errors.New("Agent disconnected; retry status or submission with the same idempotency key")
	}
}
func (s *Server) handleUpdateResponse(c *agentConnection, e protocol.Envelope) error {
	if e.Generation != c.generation || e.Sequence != 0 || e.RequestID == "" {
		return errors.New("invalid update response envelope")
	}
	var response update.Response
	if len(e.Payload) > protocol.MaxMessageBytes || update.Decode(e.Payload, &response) != nil || response.Status < 200 || response.Status > 599 {
		return errors.New("invalid update response")
	}
	c.updateMu.Lock()
	waiter := c.updateWaiters[e.RequestID]
	c.updateMu.Unlock()
	if waiter != nil {
		select {
		case waiter <- response:
		default:
		}
	}
	return nil
}

func (s *Server) invokeUpdate(ctx context.Context, rpc update.RPC) (update.Response, error) {
	if s.updateInvoke != nil {
		return s.updateInvoke(ctx, rpc)
	}
	return update.Invoke(ctx, "core", s.dataDir, rpc)
}

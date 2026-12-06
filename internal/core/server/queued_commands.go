package server

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/CST-Cat/NodeDance/internal/control"
	"github.com/CST-Cat/NodeDance/internal/core/audit"
	"github.com/CST-Cat/NodeDance/internal/protocol"
)

const (
	queuePerNode        = 1024
	queueGlobal         = 8192
	queueMaxAttempts    = 4
	queueResultWindow   = 24 * time.Hour
	queueRetention      = 7 * 24 * time.Hour
	queueSendWindow     = 3 * time.Second
	queueWakeDelay      = 15 * time.Millisecond
	queueFirstPoll      = 125 * time.Millisecond
	queueRunningPoll    = 650 * time.Millisecond
	queueInFlight       = "('dispatching','received','running')"
	queueActiveStatuses = "('queued','dispatching','received','running')"
	queueExpiredHistory = "due_at=0 AND updated_at<?"
	queuedViewColumns   = `node_id,job_id,status,attempts,created_at,updated_at,expires_at,reason,result_json,ack_at,request_hash`
	queuedViewByID      = `SELECT ` + queuedViewColumns + ` FROM queued_host_commands WHERE node_id=? AND job_id=?`
	queuedViewByKey     = `SELECT ` + queuedViewColumns + ` FROM queued_host_commands WHERE node_id=? AND key_hash=?`
)

var (
	errQueueIdentity   = errors.New("no active enrolled Agent for this node")
	errQueueConflict   = errors.New("Idempotency-Key is already bound to another command or TTL")
	errQueueLimit      = errors.New("durable command queue limit reached")
	errQueueDispatched = errors.New("command can only be cancelled in the durable queue before dispatch")
)

func (s *Server) handleCommands(w http.ResponseWriter, r *http.Request, current *session, nodeID string, suffix []string) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if len(suffix) == 0 {
		switch r.Method {
		case http.MethodGet:
			s.handleCommandList(w, r, ctx, nodeID)
		case http.MethodPost:
			key := r.Header.Get("Idempotency-Key")
			if len(key) < 8 || len(key) > 128 {
				http.Error(w, "Idempotency-Key required", http.StatusBadRequest)
				return
			}
			var spec protocol.CommandSubmission
			if !decodeJSON(w, r, &spec) {
				return
			}
			if err := protocol.ValidateCommand(spec.CommandSpec); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if spec.TTLSeconds < 0 || spec.TTLSeconds > protocol.CommandQueueMaxTTLSeconds || spec.AllowOffline && spec.TTLSeconds == 0 {
				http.Error(w, "offline delivery requires TTL 1..86400 seconds", http.StatusBadRequest)
				return
			}
			event := s.queuedAudit(r, current, "commands.submit", nodeID)
			if spec.AllowOffline {
				item, err := s.enqueueHostCommand(ctx, nodeID, key, spec, event)
				writeQueueResponse(w, r, http.StatusAccepted, item, err)
				return
			}
			id, digest := protocol.CommandJobID(key), protocol.CommandDigest(spec.CommandSpec)
			if s.commandSpoolKeys.mayContain(id) {
				stored, err := lookupQueuedCommand(ctx, s.commandSpoolByKey, nodeID, id)
				if !errors.Is(err, sql.ErrNoRows) {
					if err == nil && stored.RequestHash != digest {
						err = errQueueConflict
					}
					writeQueueResponse(w, r, http.StatusAccepted, stored, err)
					return
				}
			}
			if err := s.commandAudit.Record(ctx, event); err != nil {
				http.Error(w, "cannot record host request", http.StatusInternalServerError)
				return
			}
			ttl := spec.TTLSeconds
			if ttl == 0 {
				ttl = 120
			}
			deadline := s.now().UTC().Add(time.Duration(ttl) * time.Second)
			connection := s.agentConnectionForNode(nodeID)
			request := commandSubmissionRequest(&spec.CommandSpec, key, id, digest, deadline)
			for preference := range strings.SplitSeq(r.Header.Get("Prefer"), ",") {
				if strings.EqualFold(strings.TrimSpace(preference), control.CommandReceiptPreference) {
					request.WaitForResult = true
					break
				}
			}
			result, _, err := s.sendCommand(ctx, connection, request, false)
			if err == nil && result.Status == http.StatusAccepted && result.Error == "" && result.Job != nil &&
				result.Job.FinishedAt == nil && result.Job.ID == id && result.Job.RequestHash == digest {
				if terminal := connection.commandResult(id, digest, s.now(), request.WaitForResult); terminal != nil {
					result.Job = terminal
				}
			}
			writeHostResponse(w, result, err)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}
	id := suffix[0]
	if !validSHA256(id) {
		http.Error(w, "invalid command job ID", http.StatusBadRequest)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	stored, err := lookupQueuedCommand(ctx, s.commandSpoolByID, nodeID, id)
	if !errors.Is(err, sql.ErrNoRows) {
		if err != nil || r.Method == http.MethodGet || stored.Status != "dispatching" && stored.Status != "received" && stored.Status != "running" {
			if err == nil && r.Method == http.MethodDelete && stored.Status == "queued" {
				stored, err = s.cancelQueuedCommand(ctx, nodeID, id, s.queuedAudit(r, current, "commands.cancel", nodeID))
			}
			writeQueueResponse(w, r, http.StatusOK, stored, err)
			return
		}
		if stored.Status == "dispatching" {
			writeQueueResponse(w, r, http.StatusConflict, stored, errQueueDispatched)
			return
		}
	}
	action := "commands.get"
	if r.Method == http.MethodDelete {
		action = "commands.cancel"
		if err := audit.Record(ctx, s.store.DB, s.queuedAudit(r, current, action, nodeID)); err != nil {
			http.Error(w, "cannot record host request", http.StatusInternalServerError)
			return
		}
	}
	result, err := s.agentHost(ctx, nodeID, protocol.HostRequest{Action: action, JobID: id})
	writeHostResponse(w, result, err)
}

func commandSubmissionRequest(command *protocol.CommandSpec, key, id, digest string, expires time.Time) protocol.HostRequest {
	return protocol.HostRequest{Action: "commands.queue-submit", Command: command, IdempotencyKey: key, JobID: id, RequestHash: digest, ExpiresAt: &expires}
}

func viewQueuedCommand(q protocol.QueuedCommandJob) protocol.CommandJob {
	view := protocol.CommandJob{ID: q.ID, StartedAt: q.CreatedAt}
	if q.Result != nil {
		view = *q.Result
		if view.Status != q.Status {
			view.AgentStatus = view.Status
		}
	}
	view.Status, view.Attempts, view.ExpiresAt = q.Status, q.Attempts, &q.ExpiresAt
	view.ResultAcknowledgedAt = q.ResultAcknowledgedAt
	if q.Reason != "" && view.Error == "" {
		view.Error = q.Reason
	}
	if view.FinishedAt == nil {
		switch q.Status {
		case "succeeded", "failed", "timed_out", "expired", "cancelled", "unknown":
			view.FinishedAt = &q.UpdatedAt
		}
	}
	view.RequestHash = q.RequestHash
	return view
}

func (s *Server) handleCommandList(w http.ResponseWriter, r *http.Request, ctx context.Context, nodeID string) {
	stored, err := s.listQueuedCommands(ctx, nodeID)
	if err != nil {
		writeQueueResponse(w, r, http.StatusOK, protocol.QueuedCommandJob{}, err)
		return
	}
	result := protocol.HostResponse{Status: http.StatusOK}
	seen := make(map[string]struct{}, len(stored))
	for _, item := range stored {
		seen[item.ID] = struct{}{}
		result.Jobs = append(result.Jobs, viewQueuedCommand(item))
	}
	if s.agentConnectionForNode(nodeID) != nil {
		live, err := s.agentHost(ctx, nodeID, protocol.HostRequest{Action: "commands.list"})
		if len(stored) == 0 && (err != nil || live.Error != "") {
			writeHostResponse(w, live, err)
			return
		}
		for _, item := range live.Jobs {
			if _, stored := seen[item.ID]; !stored {
				result.Jobs = append(result.Jobs, item)
			}
		}
	}
	slices.SortFunc(result.Jobs, func(left, right protocol.CommandJob) int { return right.StartedAt.Compare(left.StartedAt) })
	result.Jobs = result.Jobs[:min(len(result.Jobs), 100)]
	writeJSON(w, http.StatusOK, result)
}

func writeQueueResponse(w http.ResponseWriter, r *http.Request, status int, item protocol.QueuedCommandJob, err error) {
	switch {
	case err == nil:
		job := viewQueuedCommand(item)
		writeJSON(w, status, protocol.HostResponse{Status: status, Job: &job})
	case errors.Is(err, sql.ErrNoRows):
		http.NotFound(w, r)
	case errors.Is(err, errQueueIdentity), errors.Is(err, errQueueConflict), errors.Is(err, errQueueDispatched):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, errQueueLimit):
		w.Header().Set("Retry-After", "1")
		http.Error(w, err.Error(), http.StatusTooManyRequests)
	default:
		http.Error(w, "durable command state unavailable", http.StatusInternalServerError)
	}
}

func (s *Server) queuedAudit(r *http.Request, current *session, action, nodeID string) audit.Event {
	return audit.Event{OccurredAt: s.now().UTC(), Action: action, Outcome: "accepted", ActorID: requestActor(r), RemoteAddr: current.RemoteAddr, Target: audit.Target{Kind: audit.TargetNode, ID: nodeID}}
}

func (s *Server) queueKey(label, value string) []byte {
	mac := hmac.New(sha256.New, s.csrfKey)
	mac.Write([]byte("queued-command/" + label + "\x00" + value))
	return mac.Sum(nil)
}

func (s *Server) queueCipher() (cipher.AEAD, error) {
	block, err := aes.NewCipher(s.queueKey("payload", ""))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

type queuedCommandReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type queuedRow interface{ Scan(...any) error }

func scanQueuedCommand(row queuedRow) (protocol.QueuedCommandJob, error) {
	var item protocol.QueuedCommandJob
	var created, updated, expires, ack int64
	var result string
	if err := row.Scan(&item.NodeID, &item.ID, &item.Status, &item.Attempts, &created, &updated, &expires, &item.Reason, &result, &ack, &item.RequestHash); err != nil {
		return protocol.QueuedCommandJob{}, err
	}
	item.CreatedAt, item.UpdatedAt, item.ExpiresAt = unixNano(created), unixNano(updated), unixNano(expires)
	if ack > 0 {
		at := unixNano(ack)
		item.ResultAcknowledgedAt = &at
	}
	if result != "" {
		item.Result = new(protocol.CommandJob)
		if err := json.Unmarshal([]byte(result), item.Result); err != nil {
			return protocol.QueuedCommandJob{}, err
		}
	}
	return item, nil
}

func lookupQueuedCommand(ctx context.Context, statement *sql.Stmt, nodeID, id string) (protocol.QueuedCommandJob, error) {
	rows, err := statement.QueryContext(ctx, nodeID, id)
	if err != nil {
		return protocol.QueuedCommandJob{}, err
	}
	defer rows.Close()
	if rows.Next() {
		return scanQueuedCommand(rows)
	}
	if err := rows.Err(); err != nil {
		return protocol.QueuedCommandJob{}, err
	}
	return protocol.QueuedCommandJob{}, sql.ErrNoRows
}

func unixNano(n int64) time.Time { return time.Unix(0, n).UTC() }

func validSHA256(value string) bool {
	if len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func readQueuedCommand(ctx context.Context, db queuedCommandReader, nodeID, id string) (protocol.QueuedCommandJob, error) {
	return scanQueuedCommand(db.QueryRowContext(ctx, queuedViewByID, nodeID, id))
}

func (s *Server) listQueuedCommands(ctx context.Context, nodeID string) ([]protocol.QueuedCommandJob, error) {
	var nodeExists int
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT 1 FROM nodes WHERE id=?`, nodeID).Scan(&nodeExists); err != nil {
		return nil, err
	}
	columns := `node_id,job_id,status,attempts,created_at,updated_at,expires_at,reason,'',ack_at,request_hash`
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT `+columns+` FROM queued_host_commands WHERE node_id=? ORDER BY created_at DESC,job_id LIMIT 100`, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]protocol.QueuedCommandJob, 0)
	for rows.Next() {
		item, err := scanQueuedCommand(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Server) enqueueHostCommand(ctx context.Context, nodeID, key string, spec protocol.CommandSubmission, event audit.Event) (protocol.QueuedCommandJob, error) {
	var empty protocol.QueuedCommandJob
	digest := protocol.CommandDigest(spec.CommandSpec)
	id := protocol.CommandJobID(key)
	tx, err := s.store.DB.BeginTx(ctx, nil)
	if err != nil {
		return empty, err
	}
	defer tx.Rollback()
	var priorID, priorDigest string
	var ttl int
	err = tx.QueryRowContext(ctx, `SELECT job_id,request_hash,ttl_seconds FROM queued_host_commands WHERE node_id=? AND key_hash=?`, nodeID, id).Scan(&priorID, &priorDigest, &ttl)
	if err == nil {
		if priorDigest != digest || ttl != spec.TTLSeconds {
			return empty, errQueueConflict
		}
		return readQueuedCommand(ctx, tx, nodeID, priorID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return empty, err
	}
	var agentID string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(d.id,'') FROM nodes n LEFT JOIN agent_devices d ON n.id=d.node_id AND d.revoked_at IS NULL WHERE n.id=?`, nodeID).Scan(&agentID); err != nil {
		return empty, err
	}
	if agentID == "" {
		return empty, errQueueIdentity
	}
	var full bool
	if err := tx.QueryRowContext(ctx, `SELECT CASE
		WHEN EXISTS(SELECT 1 FROM queued_host_commands WHERE node_id=? AND status IN `+queueActiveStatuses+` LIMIT 1 OFFSET ?) THEN 1
		ELSE EXISTS(SELECT 1 FROM queued_host_commands WHERE status IN `+queueActiveStatuses+` LIMIT 1 OFFSET ?) END`, nodeID, queuePerNode-1, queueGlobal-1).Scan(&full); err != nil {
		return empty, err
	}
	if full {
		return empty, errQueueLimit
	}
	aead, err := s.queueCipher()
	if err != nil {
		return empty, err
	}
	payload, err := json.Marshal(spec.CommandSpec)
	if err != nil {
		return empty, err
	}
	ciphertext := aead.Seal(nil, nil, payload, []byte(nodeID+id))
	now := s.now().UTC()
	expires := now.Add(time.Duration(spec.TTLSeconds) * time.Second)
	if _, err := tx.ExecContext(ctx, `INSERT INTO queued_host_commands(node_id,job_id,agent_id,actor_id,key_hash,agent_key,request_hash,command_blob,ttl_seconds,status,created_at,expires_at,updated_at,due_at) VALUES(?,?,?,?,?,?,?,?,?,'queued',?,?,?,?)`, nodeID, id, agentID, event.ActorID.Int64, id, key, digest, ciphertext, spec.TTLSeconds, now.UnixNano(), expires.UnixNano(), now.UnixNano(), now.UnixNano()); err != nil {
		return empty, err
	}
	if err := audit.Record(ctx, tx, event); err != nil {
		return empty, err
	}
	s.commandSpoolKeys.add(id)
	if err := tx.Commit(); err != nil {
		return empty, err
	}
	s.wakeCommandQueue()
	return protocol.QueuedCommandJob{NodeID: nodeID, ID: id, Status: "queued", RequestHash: digest, CreatedAt: now, UpdatedAt: now, ExpiresAt: expires}, nil
}

func (s *Server) cancelQueuedCommand(ctx context.Context, nodeID, id string, event audit.Event) (protocol.QueuedCommandJob, error) {
	var empty protocol.QueuedCommandJob
	tx, err := s.store.DB.BeginTx(ctx, nil)
	if err != nil {
		return empty, err
	}
	defer tx.Rollback()
	item, err := readQueuedCommand(ctx, tx, nodeID, id)
	if err != nil || item.Status == "cancelled" {
		return item, err
	}
	if item.Status != "queued" {
		return empty, errQueueDispatched
	}
	if _, err := tx.ExecContext(ctx, `UPDATE queued_host_commands SET status='cancelled',updated_at=?,due_at=0,reason='cancelled_before_dispatch',command_blob=NULL WHERE node_id=? AND job_id=?`, event.OccurredAt.UnixNano(), nodeID, id); err != nil {
		return empty, err
	}
	if err := audit.Record(ctx, tx, event); err != nil {
		return empty, err
	}
	if err := tx.Commit(); err != nil {
		return empty, err
	}
	item.Status, item.Reason, item.UpdatedAt = "cancelled", "cancelled_before_dispatch", event.OccurredAt
	return item, nil
}

type dueCommand struct {
	node, id, agent, key, digest, status string
	blob                                 []byte
	attempts                             int
	actor                                int64
	expires, dispatchUntil, updated      int64
	ackPending, agentActive              bool
}

type queueWork struct {
	node           string
	acknowledgment bool
}

func (s *Server) dueQueuedCommands(ctx context.Context) ([]dueCommand, error) {
	now := s.now().UnixNano()
	reader := s.store.Reader()
	var hasDue bool
	if err := reader.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM queued_host_commands WHERE due_at>0 AND due_at<=?)`, now).Scan(&hasDue); err != nil || !hasDue {
		return nil, err
	}
	s.agentConnectionsMu.RLock()
	var devices []string
	for _, connection := range s.agentConnections {
		if connection.capabilityEnabled(protocol.CapabilityCommandQueue) && connection.capabilityEnabled(protocol.CapabilityHost) {
			devices = append(devices, connection.agentID)
		}
	}
	s.agentConnectionsMu.RUnlock()
	available, err := json.Marshal(devices)
	if err != nil {
		return nil, err
	}
	rows, err := reader.QueryContext(ctx, `WITH ranked AS (
		SELECT q.node_id,q.job_id,q.due_at,q.created_at,a.id IS NOT NULL AS agent_active,
			ROW_NUMBER() OVER (PARTITION BY q.node_id,q.ack_pending ORDER BY q.due_at,q.created_at,q.job_id) AS node_rank
		FROM queued_host_commands q LEFT JOIN agent_devices a ON a.id=q.agent_id AND a.node_id=q.node_id AND a.revoked_at IS NULL
		WHERE q.due_at>0 AND q.due_at<=? AND (
			a.id IS NULL OR
			CASE WHEN q.ack_pending THEN q.updated_at+? WHEN q.status='queued' THEN q.expires_at ELSE q.expires_at+? END <=? OR
			(q.agent_id IN (SELECT value FROM json_each(?)) AND (q.status!='queued' OR NOT EXISTS (
				SELECT 1 FROM queued_host_commands previous WHERE previous.node_id=q.node_id AND previous.agent_id=q.agent_id AND previous.status IN `+queueInFlight+`)))
		)
	), candidates AS (
		SELECT node_id,job_id,due_at,created_at,agent_active FROM ranked WHERE node_rank=1
		ORDER BY due_at,created_at,job_id LIMIT 128
	)
	SELECT q.node_id,q.job_id,q.agent_id,q.agent_key,q.request_hash,q.status,q.command_blob,q.attempts,q.actor_id,
		q.expires_at,q.dispatch_until,q.updated_at,q.ack_pending,candidates.agent_active
	FROM candidates JOIN queued_host_commands q USING(node_id,job_id)
	ORDER BY candidates.due_at,candidates.created_at,candidates.job_id`, now, int64(queueResultWindow), int64(queueResultWindow), now, string(available))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []dueCommand
	for rows.Next() {
		var job dueCommand
		if err := rows.Scan(&job.node, &job.id, &job.agent, &job.key, &job.digest, &job.status, &job.blob, &job.attempts, &job.actor, &job.expires, &job.dispatchUntil, &job.updated, &job.ackPending, &job.agentActive); err != nil {
			return nil, err
		}
		out = append(out, job)
	}
	return out, rows.Err()
}

func (s *Server) wakeCommandQueue() {
	select {
	case s.commandQueueReady <- struct{}{}:
	default:
	}
}

func (s *Server) runQueuedCommands() {
	ctx := s.agentContext
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	wake := time.NewTimer(time.Hour)
	wake.Stop()
	defer wake.Stop()
	var ready <-chan time.Time
	var active sync.WaitGroup
	defer active.Wait()
	tracked := map[queueWork]bool{}
	done := make(chan queueWork, 64)
	for {
		select {
		case <-ctx.Done():
			return
		case key := <-done:
			delete(tracked, key)
		case result := <-s.commandQueueResults:
			job := dueCommand{node: result.node, agent: result.agent, id: result.job.ID, digest: result.job.RequestHash}
			if err := s.observeQueuedResult(ctx, job, protocol.HostResponse{Status: http.StatusOK, Job: result.job}); err != nil && ctx.Err() == nil {
				log.Printf("NodeDance command result notification: %v", err)
			}
		case <-s.commandQueueReady:
		case <-ticker.C:
		case <-ready:
			ready = nil
			if len(tracked) < cap(done) {
				s.dispatchDueCommands(ctx, &active, tracked, done)
			}
			continue
		}
		if ready == nil && len(tracked) < cap(done) {
			wake.Reset(queueWakeDelay)
			ready = wake.C
		}
	}
}

func (s *Server) runQueuedCommandRetention() {
	ctx := s.agentContext
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.pruneQueuedCommands(ctx, s.now().Add(-queueRetention).UnixNano()); err != nil && ctx.Err() == nil {
				log.Printf("NodeDance command queue retention: %v", err)
			}
		}
	}
}

func (s *Server) pruneQueuedCommands(ctx context.Context, cutoff int64) error {
	const batchSize = 512
	for {
		result, err := s.store.DB.ExecContext(ctx, `DELETE FROM queued_host_commands WHERE rowid IN (
			SELECT rowid FROM queued_host_commands WHERE `+queueExpiredHistory+` ORDER BY updated_at LIMIT ?
		)`, cutoff, batchSize)
		if err != nil {
			return err
		}
		removed, err := result.RowsAffected()
		if err != nil || removed < batchSize {
			return err
		}
	}
}

func (s *Server) dispatchDueCommands(ctx context.Context, active *sync.WaitGroup, tracked map[queueWork]bool, done chan<- queueWork) {
	jobs, err := s.dueQueuedCommands(ctx)
	if err != nil && ctx.Err() == nil {
		log.Printf("NodeDance command queue read: %v", err)
	}
	for _, job := range jobs {
		if len(tracked) == cap(done) {
			break
		}
		key := queueWork{node: job.node, acknowledgment: job.ackPending}
		if tracked[key] {
			continue
		}
		tracked[key] = true
		active.Go(func() {
			defer func() { done <- key }()
			if err := s.processQueuedCommand(ctx, job); err != nil && ctx.Err() == nil {
				log.Printf("NodeDance command queue update: %v", err)
			}
		})
	}
}

func (s *Server) processQueuedCommand(ctx context.Context, job dueCommand) error {
	now := s.now().UTC()
	c := s.agentConnectionForNode(job.node)
	if c == nil || c.agentID != job.agent || !c.capabilityEnabled(protocol.CapabilityCommandQueue) || !c.capabilityEnabled(protocol.CapabilityHost) {
		c = nil
	}
	if job.ackPending {
		return s.ackQueuedResult(ctx, job, c, now)
	}
	if job.status == "queued" {
		return s.dispatchQueuedCommand(ctx, job, c, now)
	}
	if !job.agentActive || now.After(unixNano(job.expires).Add(queueResultWindow)) {
		return s.saveQueuedResult(ctx, job, "unknown", "agent_result_unavailable", nil)
	}
	if c == nil {
		return s.deferQueuedCommand(ctx, job, now.Add(2*time.Second))
	}
	requestCtx, cancel := context.WithTimeout(ctx, queueSendWindow)
	defer cancel()
	response, _, err := s.sendAgentHost(requestCtx, c, protocol.HostRequest{Action: "commands.get", JobID: job.id})
	if err != nil || response.Status == http.StatusTooManyRequests || response.Status >= 500 {
		return s.deferQueuedCommand(ctx, job, now.Add(2*time.Second))
	}
	if response.Status == http.StatusNotFound {
		if now.Before(unixNano(job.dispatchUntil).Add(time.Second)) {
			return s.deferQueuedCommand(ctx, job, now.Add(time.Second))
		}
		return s.saveQueuedResult(ctx, job, "unknown", "agent_has_no_durable_receipt", nil)
	}
	return s.observeQueuedResult(ctx, job, response)
}

func (s *Server) dispatchQueuedCommand(ctx context.Context, job dueCommand, c *agentConnection, now time.Time) error {
	expires := unixNano(job.expires)
	if !now.Before(expires) {
		return s.saveQueuedResult(ctx, job, "expired", "expired_before_dispatch", nil)
	}
	if !job.agentActive {
		return s.saveQueuedResult(ctx, job, "cancelled", "agent_enrollment_ended", nil)
	}
	if c == nil {
		next := now.Add(time.Second)
		if expires.Before(next) {
			next = expires
		}
		return s.deferQueuedCommand(ctx, job, next)
	}
	if job.attempts >= queueMaxAttempts {
		return s.saveQueuedResult(ctx, job, "failed", "dispatch_attempt_limit", nil)
	}
	aead, err := s.queueCipher()
	if err != nil {
		return err
	}
	payload, err := aead.Open(nil, nil, job.blob, []byte(job.node+job.id))
	var command protocol.CommandSpec
	if err != nil || json.Unmarshal(payload, &command) != nil || protocol.CommandDigest(command) != job.digest {
		return s.saveQueuedResult(ctx, job, "failed", "stored_intent_invalid", nil)
	}
	tx, err := s.store.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var enabled bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id=? AND enabled=1 AND role=?)`, job.actor, "administrator").Scan(&enabled); err != nil {
		return err
	}
	if !enabled {
		if err := tx.Rollback(); err != nil {
			return err
		}
		return s.saveQueuedResult(ctx, job, "cancelled", "submitting_administrator_no_longer_authorized", nil)
	}
	now = s.now().UTC()
	if !now.Before(expires) {
		return nil
	}
	deadline := now.Add(queueSendWindow)
	if expires.Before(deadline) {
		deadline = expires
	}
	claimed, err := tx.ExecContext(ctx, `UPDATE queued_host_commands SET status='dispatching',attempts=attempts+1,dispatch_until=?,updated_at=?,due_at=? WHERE node_id=? AND job_id=? AND status='queued'
		AND EXISTS(SELECT 1 FROM agent_devices a WHERE a.id=queued_host_commands.agent_id AND a.revoked_at IS NULL)
		AND NOT EXISTS(SELECT 1 FROM queued_host_commands previous WHERE previous.node_id=queued_host_commands.node_id AND previous.agent_id=queued_host_commands.agent_id AND previous.status IN `+queueInFlight+`)`,
		deadline.UnixNano(), now.UnixNano(), deadline.UnixNano(), job.node, job.id)
	if err != nil {
		return err
	}
	n, err := claimed.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	job.status, job.attempts = "dispatching", job.attempts+1
	requestCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if requestCtx.Err() != nil {
		return s.queueDefiniteRetry(ctx, job)
	}
	req := commandSubmissionRequest(&command, job.key, job.id, job.digest, expires)
	req.WaitForResult = true
	response, sent, err := s.sendCommand(requestCtx, c, req, true)
	if !sent || err == nil && response.Status == http.StatusTooManyRequests {
		now := s.now().UTC().UnixNano()
		_, err := s.store.DB.ExecContext(ctx, `UPDATE queued_host_commands SET status='queued',attempts=attempts-1,reason='waiting_for_agent_capacity',updated_at=?,due_at=? WHERE node_id=? AND job_id=? AND status='dispatching'`, now, min(now+int64(500*time.Millisecond), job.expires), job.node, job.id)
		return err
	}
	if err != nil {
		return nil
	}
	if response.Status == http.StatusGone {
		return s.queueDefiniteRetry(ctx, job)
	}
	if response.Status == http.StatusBadRequest {
		return s.saveQueuedResult(ctx, job, "failed", "agent_rejected_intent", nil)
	}
	return s.observeQueuedResult(ctx, job, response)
}

func (s *Server) queueDefiniteRetry(ctx context.Context, job dueCommand) error {
	now := s.now().UTC()
	delay := time.Duration(1<<min(job.attempts-1, 3)) * 500 * time.Millisecond
	_, err := s.store.DB.ExecContext(ctx, `UPDATE queued_host_commands SET status='queued',reason='retry_after_definite_nonacceptance',updated_at=?,due_at=? WHERE node_id=? AND job_id=? AND status='dispatching'`, now.UnixNano(), min(now.Add(delay).UnixNano(), job.expires), job.node, job.id)
	return err
}

func (s *Server) deferQueuedCommand(ctx context.Context, job dueCommand, next time.Time) error {
	_, err := s.store.DB.ExecContext(ctx, `UPDATE queued_host_commands SET due_at=? WHERE node_id=? AND job_id=? AND status=? AND due_at>0`, next.UnixNano(), job.node, job.id, job.status)
	return err
}

func (s *Server) observeQueuedResult(ctx context.Context, job dueCommand, response protocol.HostResponse) error {
	result := response.Job
	if result == nil || result.ID != job.id || result.RequestHash != job.digest || (response.Status != http.StatusAccepted && response.Status != http.StatusOK) {
		return s.deferQueuedCommand(ctx, job, s.now().Add(time.Second))
	}
	switch result.Status {
	case "received", "running":
		now := s.now().UTC()
		delay := queueRunningPoll
		if job.status == "dispatching" {
			delay = queueFirstPoll
		}
		_, err := s.store.DB.ExecContext(ctx, `UPDATE queued_host_commands SET status=?,reason='',updated_at=?,due_at=?,command_blob=NULL WHERE node_id=? AND job_id=? AND status=?`, result.Status, now.UnixNano(), now.Add(delay).UnixNano(), job.node, job.id, job.status)
		return err
	case "succeeded", "failed", "timed_out", "cancelled", "expired", "interrupted", "unknown":
		if result.FinishedAt == nil {
			return s.deferQueuedCommand(ctx, job, s.now().Add(time.Second))
		}
		if result.Status == "interrupted" || result.Status == "unknown" {
			return s.saveQueuedResult(ctx, job, "unknown", "agent_reported_uncertain_execution", result)
		}
		return s.saveQueuedResult(ctx, job, result.Status, "", result)
	default:
		return s.deferQueuedCommand(ctx, job, s.now().Add(time.Second))
	}
}

func (s *Server) saveQueuedResult(ctx context.Context, job dueCommand, status, reason string, result *protocol.CommandJob) error {
	now := s.now().UTC()
	var next, acknowledged int64
	var encoded string
	if result != nil {
		body, err := json.Marshal(result)
		if err != nil {
			return err
		}
		encoded = string(body)
		if result.ResultConfirmedAt != nil {
			acknowledged = result.ResultConfirmedAt.UnixNano()
		} else {
			next = now.UnixNano()
		}
	}
	const updateResult = `UPDATE queued_host_commands SET status=?,reason=?,result_json=?,command_blob=NULL,updated_at=?,due_at=?,ack_pending=?,ack_at=? WHERE node_id=? AND job_id=?`
	args := []any{status, reason, encoded, now.UnixNano(), next, next > 0, acknowledged, job.node, job.id}
	if job.status == "" {
		_, err := s.store.DB.ExecContext(ctx, updateResult+` AND agent_id=? AND request_hash=? AND status IN `+queueInFlight+`
			AND EXISTS (SELECT 1 FROM agent_devices a WHERE a.id=queued_host_commands.agent_id AND a.node_id=queued_host_commands.node_id AND a.revoked_at IS NULL)`, append(args, job.agent, job.digest)...)
		return err
	}
	_, err := s.store.DB.ExecContext(ctx, updateResult+` AND status=?`, append(args, job.status)...)
	return err
}

func (s *Server) ackQueuedResult(ctx context.Context, job dueCommand, c *agentConnection, now time.Time) error {
	var acknowledged int64
	if job.agentActive && now.Before(unixNano(job.updated).Add(queueResultWindow)) {
		if c == nil {
			return s.deferQueuedCommand(ctx, job, now.Add(2*time.Second))
		}
		requestCtx, cancel := context.WithTimeout(ctx, queueSendWindow)
		defer cancel()
		response, _, err := s.sendAgentHost(requestCtx, c, protocol.HostRequest{Action: "commands.queue-ack", JobID: job.id, RequestHash: job.digest})
		if err != nil || response.Status != http.StatusOK {
			return s.deferQueuedCommand(ctx, job, now.Add(3*time.Second))
		}
		acknowledged = s.now().UnixNano()
	}
	_, err := s.store.DB.ExecContext(ctx, `UPDATE queued_host_commands SET ack_at=?,ack_pending=0,due_at=0 WHERE node_id=? AND job_id=? AND ack_pending=1`, acknowledged, job.node, job.id)
	return err
}

package hostcontrol

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/CST-Cat/NodeDance/internal/agent/localstate"
	"github.com/CST-Cat/NodeDance/internal/agent/sshdiscovery"
	"github.com/CST-Cat/NodeDance/internal/protocol"
	"github.com/CST-Cat/NodeDance/internal/sshconnection"
	"github.com/CST-Cat/NodeDance/internal/update"
)

type Manager struct {
	sshMu           sync.Mutex
	sshInfo         sshconnection.Info
	mu              sync.Mutex
	closed          bool
	cancel          context.CancelFunc
	settings        protocol.AgentSettings
	dir             string
	ctx             context.Context
	running         map[string]runningCommand
	pending         []pendingCommand
	wg              sync.WaitGroup
	archive         *sql.DB
	archivedCommand *sql.Stmt
	history         map[string]protocol.CommandJob
	results         chan protocol.CommandJob
}

const commandWorkers = 4
const commandQueueSize = 64
const commandReceiptWait = 25 * time.Millisecond

type runningCommand struct {
	cancel  context.CancelFunc
	receipt chan protocol.CommandJob
}

type pendingCommand struct {
	job      protocol.CommandJob
	spec     protocol.CommandSpec
	deadline time.Time
	timer    *time.Timer
	receipt  chan protocol.CommandJob
}

func Open(ctx context.Context, dir string) (*Manager, error) {
	if err := localstate.Directory(dir); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	opened := false
	defer func() {
		if !opened {
			cancel()
		}
	}()
	m := &Manager{cancel: cancel, settings: protocol.DefaultAgentSettings(), dir: dir, ctx: ctx, running: map[string]runningCommand{}, history: map[string]protocol.CommandJob{}, results: make(chan protocol.CommandJob, 8)}
	err := localstate.Read(filepath.Join(dir, "settings.json"), &m.settings)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := protocol.ValidateAgentSettings(m.settings); err != nil {
		return nil, err
	}
	if err := localstate.Directory(filepath.Join(dir, "commands")); err != nil {
		return nil, err
	}
	if err := m.openArchive(); err != nil {
		cancel()
		return nil, err
	}
	defer func() {
		if !opened {
			m.archivedCommand.Close()
			m.archive.Close()
		}
	}()
	files, err := filepath.Glob(filepath.Join(dir, "commands", "*.json"))
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		var j protocol.CommandJob
		if err := localstate.Read(f, &j); err != nil {
			return nil, err
		}
		if j.Status == "received" || j.Status == "running" {
			j.Status = "interrupted"
			now := time.Now().UTC()
			j.FinishedAt = &now
			j.Error = "Agent restarted during execution; command was not replayed"
			if err := localstate.Write(f, j); err != nil {
				return nil, err
			}
		}
		j.Output = ""
		m.history[j.ID] = j
	}
	if _, err := m.cleanupLocked(time.Now()); err != nil {
		return nil, err
	}
	opened = true
	m.wg.Add(1)
	go m.historyLoop()
	return m, nil
}
func (m *Manager) Settings() protocol.AgentSettings {
	m.mu.Lock()
	defer m.mu.Unlock()
	return cloneSettings(m.settings)
}

func (m *Manager) Results() <-chan protocol.CommandJob {
	return m.results
}

func cloneSettings(s protocol.AgentSettings) protocol.AgentSettings {
	if s.Observability != nil {
		o := *s.Observability
		s.Observability = &o
	}

	s.IncludeInterfaces = append([]string{}, s.IncludeInterfaces...)
	s.ExcludeInterfaces = append([]string{}, s.ExcludeInterfaces...)
	s.IncludeMountpoints = append([]string{}, s.IncludeMountpoints...)
	return s
}
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	m.cancel()
	m.cancelCommandsLocked()
	m.mu.Unlock()
	m.wg.Wait()
	if m.archive != nil {
		m.archivedCommand.Close()
		m.archive.Close()
	}
}
func (m *Manager) Handle(ctx context.Context, req protocol.HostRequest) protocol.HostResponse {
	fail := func(status int, e error) protocol.HostResponse {
		return protocol.HostResponse{Status: status, Error: e.Error()}
	}
	switch req.Action {
	case "settings.get":
		s := m.Settings()
		return protocol.HostResponse{Status: 200, Settings: &s}
	case "settings.put":
		if req.Settings == nil {
			return fail(400, errors.New("settings are required"))
		}
		if err := protocol.ValidateAgentSettings(*req.Settings); err != nil {
			return fail(400, err)
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if err := localstate.Write(filepath.Join(m.dir, "settings.json"), req.Settings); err != nil {
			return fail(500, errors.New("could not persist settings"))
		}
		m.settings = cloneSettings(*req.Settings)
		if m.settings.DisableRemoteControl {
			m.cancelCommandsLocked()
		}
		saved := cloneSettings(m.settings)
		return protocol.HostResponse{Status: 200, Settings: &saved}
	case "diagnostics":
		m.sshMu.Lock()
		if time.Since(m.sshInfo.SampledAt) > 30*time.Second || m.sshInfo.Status == "" {
			m.sshInfo = sshdiscovery.Discover(m.ctx)
		}
		ssh := m.sshInfo
		m.sshMu.Unlock()
		s := m.Settings()
		return protocol.HostResponse{Status: 200, Settings: &s, SSH: &ssh, Diagnostics: map[string]any{"uid": os.Geteuid(), "pid": os.Getpid(), "stateDirectory": m.dir, "credential": "[redacted]", "settingsApply": "sampling on next interval; connection settings on reconnect", "updates": "built-in"}}
	case "commands.queue-submit":
		j, receipt, err := m.submit(req)
		if err != nil {
			if errors.Is(err, errCommandBusy) {
				return fail(429, err)
			}
			if errors.Is(err, errCommandExpired) {
				return fail(410, err)
			}
			return fail(400, err)
		}
		if receipt != nil {
			j = m.awaitReceipt(ctx, j, receipt)
		}
		return protocol.HostResponse{Status: 202, Job: &j}
	case "commands.queue-ack":
		if !validJobID(req.JobID) {
			return fail(400, errors.New("invalid command job ID"))
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.confirmResult(req)
	case "commands.get", "commands.cancel":
		if !validJobID(req.JobID) {
			return fail(400, errors.New("invalid command job ID"))
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		var j protocol.CommandJob
		if e := m.readJob(req.JobID, &j); errors.Is(e, os.ErrNotExist) {
			return fail(404, errors.New("command job not found"))
		} else if e != nil {
			return fail(500, errors.New("command state unavailable"))
		}
		if req.Action == "commands.cancel" {
			if run, ok := m.running[req.JobID]; ok {
				run.cancel()
			} else if index := m.pendingCommand(req.JobID); index >= 0 {
				j = m.finishPendingLocked(index, "cancelled", "command cancelled before execution")
			}
		}
		return protocol.HostResponse{Status: 200, Job: &j}
	case "commands.cleanup":
		m.mu.Lock()
		defer m.mu.Unlock()
		result, err := m.cleanupLocked(time.Now())
		if err != nil {
			return fail(500, err)
		}
		return protocol.HostResponse{Status: 200, Cleanup: &result}
	case "commands.list":
		m.mu.Lock()
		defer m.mu.Unlock()
		jobs := make([]protocol.CommandJob, 0, len(m.history))
		for _, j := range m.history {
			j.Output = ""
			jobs = append(jobs, j)
		}
		rows, err := m.archive.Query("SELECT job_json FROM command_archive ORDER BY started_at DESC LIMIT 100")
		if err != nil {
			return fail(500, err)
		}
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return fail(500, err)
			}
			var j protocol.CommandJob
			if err := json.Unmarshal([]byte(raw), &j); err != nil {
				rows.Close()
				return fail(500, err)
			}
			if _, exists := m.history[j.ID]; !exists {
				jobs = append(jobs, j)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return fail(500, err)
		}
		sort.Slice(jobs, func(i, j int) bool { return jobs[i].StartedAt.After(jobs[j].StartedAt) })
		if len(jobs) > 100 {
			jobs = jobs[:100]
		}
		return protocol.HostResponse{Status: 200, Jobs: jobs}
	default:
		return fail(400, errors.New("unsupported host operation"))
	}
}
func validJobID(id string) bool {
	if len(id) != 64 {
		return false
	}
	_, e := hex.DecodeString(id)
	return e == nil
}
func (m *Manager) jobPath(id string) string { return filepath.Join(m.dir, "commands", id+".json") }

var (
	errCommandBusy    = errors.New("Agent command queue is full")
	errCommandExpired = errors.New("command expired before execution")
)

func (m *Manager) submit(req protocol.HostRequest) (protocol.CommandJob, chan protocol.CommandJob, error) {
	if req.Command == nil || req.ExpiresAt == nil || req.RequestHash != protocol.CommandDigest(*req.Command) {
		return protocol.CommandJob{}, nil, errors.New("invalid command envelope")
	}
	if e := protocol.ValidateCommand(*req.Command); e != nil {
		return protocol.CommandJob{}, nil, e
	}
	if len(req.IdempotencyKey) < 8 || len(req.IdempotencyKey) > 128 {
		return protocol.CommandJob{}, nil, errors.New("Idempotency-Key must contain 8..128 bytes")
	}
	id := protocol.CommandJobID(req.IdempotencyKey)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.settings.DisableRemoteControl {
		return protocol.CommandJob{}, nil, errors.New("remote script execution disabled by Agent settings")
	}
	if m.closed {
		return protocol.CommandJob{}, nil, errors.New("Agent is shutting down")
	}
	var j protocol.CommandJob
	if err := m.readJob(id, &j); err == nil {
		if j.RequestHash != req.RequestHash {
			return j, nil, errors.New("idempotency key was used for a different command")
		}
		return j, nil, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return j, nil, errors.New("command state unavailable")
	}
	if !time.Now().Before(*req.ExpiresAt) {
		return j, nil, errCommandExpired
	}
	if len(m.pending) >= commandQueueSize {
		return j, nil, errCommandBusy
	}
	if len(m.history) >= maxCommandHistoryFiles {
		if _, err := m.cleanupLocked(time.Now()); err != nil {
			return j, nil, err
		}
		if len(m.history) >= maxCommandHistoryFiles {
			return j, nil, errors.New("command history is occupied by unresolved work")
		}
	}
	j = protocol.CommandJob{ID: id, Status: "received", StartedAt: time.Now().UTC(), RequestHash: req.RequestHash}
	if len(m.pending) == 0 && len(m.running) < commandWorkers {
		j.Status = "running"
	}
	if err := localstate.Write(m.jobPath(id), j); err != nil {
		return j, nil, err
	}
	m.history[id] = j
	work := pendingCommand{job: j, spec: *req.Command, deadline: *req.ExpiresAt}
	if j.Status == "received" {
		work.timer = time.AfterFunc(time.Until(work.deadline), func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if index := m.pendingCommand(id); index >= 0 {
				m.finishPendingLocked(index, "expired", errCommandExpired.Error())
			}
		})
	} else if req.WaitForResult {
		work.receipt = make(chan protocol.CommandJob, 1)
	}
	m.pending = append(m.pending, work)
	m.startCommandsLocked()
	return j, work.receipt, nil
}

func (m *Manager) awaitReceipt(ctx context.Context, accepted protocol.CommandJob, receipt chan protocol.CommandJob) protocol.CommandJob {
	timer := time.NewTimer(commandReceiptWait)
	defer timer.Stop()
	select {
	case result := <-receipt:
		return result
	case <-timer.C:
	case <-ctx.Done():
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if run := m.running[accepted.ID]; run.receipt == receipt {
		run.receipt = nil
		m.running[accepted.ID] = run
	}
	select {
	case result := <-receipt:
		return result
	default:
		return accepted
	}
}

func (m *Manager) pendingCommand(id string) int {
	return slices.IndexFunc(m.pending, func(work pendingCommand) bool { return work.job.ID == id })
}

func (m *Manager) finishPendingLocked(index int, status, reason string) protocol.CommandJob {
	work := m.pending[index]
	m.pending = slices.Delete(m.pending, index, index+1)
	if work.timer != nil {
		work.timer.Stop()
	}
	now := time.Now().UTC()
	work.job.Status, work.job.Error, work.job.FinishedAt = status, reason, &now
	m.finishLocked(work.job)
	return m.history[work.job.ID]
}

func (m *Manager) cancelCommandsLocked() {
	for _, run := range m.running {
		run.cancel()
	}
	for len(m.pending) > 0 {
		m.finishPendingLocked(len(m.pending)-1, "cancelled", "command cancelled before execution")
	}
}

func (m *Manager) startCommandsLocked() {
	for !m.closed && !m.settings.DisableRemoteControl && m.ctx.Err() == nil && len(m.running) < commandWorkers && len(m.pending) > 0 {
		work := m.pending[0]
		m.pending = slices.Delete(m.pending, 0, 1)
		if work.timer != nil {
			work.timer.Stop()
		}
		ctx, cancel := context.WithTimeout(m.ctx, time.Duration(work.spec.TimeoutSeconds)*time.Second)
		m.running[work.job.ID] = runningCommand{cancel: cancel, receipt: work.receipt}
		m.wg.Go(func() {
			defer cancel()
			if job, started := m.startQueued(ctx, work.job, work.deadline); started {
				m.execute(ctx, job, work.spec.Script)
			}
		})
	}
}

type outputBuffer struct {
	mu        sync.Mutex
	data      []byte
	truncated bool
}

func (b *outputBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	remaining := (128 << 10) - len(b.data)
	if len(p) > remaining {
		b.truncated = true
		p = p[:remaining]
	}
	b.data = append(b.data, p...)
	return n, nil
}
func (m *Manager) execute(ctx context.Context, j protocol.CommandJob, script string) {
	cmd := exec.CommandContext(ctx, "/bin/sh", "-s")
	cmd.Stdin = strings.NewReader(script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	cmd.WaitDelay = time.Second
	output := &outputBuffer{}
	cmd.Stdout = output
	cmd.Stderr = output
	err := cmd.Run()
	code := 0
	j.Status = "succeeded"
	if err != nil {
		code = -1
		j.Status = "failed"
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		}
		j.Error = "command failed"
	}
	if ctx.Err() != nil {
		j.Status = "cancelled"
		j.Error = "command cancelled"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			j.Status = "timed_out"
			j.Error = "command timeout"
		}
	}
	now := time.Now().UTC()
	j.FinishedAt = &now
	j.ExitCode = &code
	output.mu.Lock()
	j.Output = strings.ToValidUTF8(string(output.data), "�")
	j.Truncated = output.truncated
	if len(j.Output) > 128<<10 {
		j.Output = j.Output[:128<<10]
		for !utf8.ValidString(j.Output) {
			j.Output = j.Output[:len(j.Output)-1]
		}
		j.Truncated = true
	}
	output.mu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finishLocked(j)
}

func (m *Manager) startQueued(ctx context.Context, j protocol.CommandJob, deadline time.Time) (protocol.CommandJob, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	if ctx.Err() != nil {
		j.Status, j.Error = "cancelled", "command cancelled before execution"
	} else if !now.Before(deadline) {
		j.Status, j.Error = "expired", errCommandExpired.Error()
	} else if j.Status == "running" {
		return j, true
	} else {
		j.Status, j.StartedAt = "running", now
		if err := localstate.Write(m.jobPath(j.ID), j); err != nil {
			j.Status, j.Error = "unknown", "could not durably mark command start"
		} else if time.Now().Before(deadline) {
			m.history[j.ID] = j
			return j, true
		} else {
			j.Status, j.Error = "expired", errCommandExpired.Error()
		}
	}
	now = time.Now().UTC()
	j.FinishedAt = &now
	m.finishLocked(j)
	return j, false
}

func (m *Manager) finishLocked(j protocol.CommandJob) {
	if err := localstate.Write(m.jobPath(j.ID), j); err != nil {
		j.Status = "unknown"
		j.Error = "command result persistence failed; inspect before issuing a new command"
		fmt.Fprintln(os.Stderr, "could not persist command result")
	} else if receipt := m.running[j.ID].receipt; receipt != nil {
		receipt <- j
	} else if j.CanNotify() {
		select {
		case m.results <- j:
		default:
		}
	}
	delete(m.running, j.ID)
	j.Output = ""
	m.history[j.ID] = j
	m.startCommandsLocked()
}

func (m *Manager) confirmResult(req protocol.HostRequest) protocol.HostResponse {
	var job protocol.CommandJob
	if err := m.readJob(req.JobID, &job); errors.Is(err, os.ErrNotExist) {
		return protocol.HostResponse{Status: 404, Error: "command job not found"}
	} else if err != nil {
		return protocol.HostResponse{Status: 500, Error: "command state unavailable"}
	}
	if job.FinishedAt == nil || job.RequestHash != req.RequestHash {
		return protocol.HostResponse{Status: 409, Error: "command result is not identifiable"}
	}
	if job.ResultConfirmedAt == nil {
		now := time.Now().UTC()
		job.ResultConfirmedAt = &now
		var err error
		if job.Archived {
			data, encodeErr := json.Marshal(job)
			err = encodeErr
			if err == nil {
				_, err = m.archive.Exec("UPDATE command_archive SET job_json=? WHERE id=?", string(data), job.ID)
			}
		} else {
			err = localstate.Write(m.jobPath(job.ID), job)
		}
		if err != nil {
			return protocol.HostResponse{Status: 500, Error: "could not persist result acknowledgement"}
		}
		if !job.Archived {
			job.Output = ""
			m.history[job.ID] = job
		}
	}
	return protocol.HostResponse{Status: 200}
}

func eligibleAutomaticUpdate(channel string, check update.Check) bool {
	if !check.Configured || !check.Available {
		return false
	}
	return channel == update.ChannelDev || check.Current != "dev" && !update.ValidDevVersion(check.Current)
}

func newAutomaticUpdateKey(version string) (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	return "auto-agent-" + version + "-" + hex.EncodeToString(nonce[:]), nil
}

func (m *Manager) RunUpdates() {
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-timer.C:
		}
		s := m.Settings()
		if s.AutoUpdate {
			ctx, cancel := context.WithTimeout(m.ctx, 60*time.Second)
			r := update.Request{Component: "agent"}
			if s.UpdateChannel == update.ChannelDev {
				r.Version = update.ChannelDev
			}
			response, err := update.Invoke(ctx, "agent", m.dir, update.RPC{Action: "check", Request: r})
			if err == nil && response.Status == 200 {
				var check update.Check
				if json.Unmarshal(response.Data, &check) == nil && eligibleAutomaticUpdate(s.UpdateChannel, check) {
					r.Confirm = true
					r.Version = check.Release.Version
					if key, err := newAutomaticUpdateKey(r.Version); err == nil {
						_, _ = update.Invoke(ctx, "agent", m.dir, update.RPC{Action: "apply", Request: r, IdempotencyKey: key})
					}
				}
			}
			cancel()
		}
		timer.Reset(time.Duration(s.UpdateIntervalHours) * time.Hour)
	}
}

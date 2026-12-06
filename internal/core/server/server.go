package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CST-Cat/NodeDance/internal/control"
	"github.com/CST-Cat/NodeDance/internal/core/agents"
	corealerts "github.com/CST-Cat/NodeDance/internal/core/alerts"
	"github.com/CST-Cat/NodeDance/internal/core/audit"
	"github.com/CST-Cat/NodeDance/internal/core/auth"
	corecompose "github.com/CST-Cat/NodeDance/internal/core/compose"
	"github.com/CST-Cat/NodeDance/internal/core/config"
	coreprefs "github.com/CST-Cat/NodeDance/internal/core/containerprefs"
	"github.com/CST-Cat/NodeDance/internal/core/dashboard"
	coredocker "github.com/CST-Cat/NodeDance/internal/core/docker"
	"github.com/CST-Cat/NodeDance/internal/core/domains"
	"github.com/CST-Cat/NodeDance/internal/core/feeds"
	"github.com/CST-Cat/NodeDance/internal/core/geolocation"
	"github.com/CST-Cat/NodeDance/internal/core/guest"
	corehistory "github.com/CST-Cat/NodeDance/internal/core/history"
	coremetrics "github.com/CST-Cat/NodeDance/internal/core/metrics"
	coreprobes "github.com/CST-Cat/NodeDance/internal/core/probes"
	coreretention "github.com/CST-Cat/NodeDance/internal/core/retention"
	"github.com/CST-Cat/NodeDance/internal/core/storage"
	coretasks "github.com/CST-Cat/NodeDance/internal/core/tasks"
	"github.com/CST-Cat/NodeDance/internal/core/webassets"
	"github.com/CST-Cat/NodeDance/internal/protocol"
	"github.com/CST-Cat/NodeDance/internal/update"
)

type Options struct {
	CertificateIssuer         domains.Issuer
	JSONReadTimeout           time.Duration
	TransferReadTimeout       time.Duration
	MaxConcurrentRequests     int
	UpdateInvoke              func(context.Context, update.RPC) (update.Response, error)
	DataDir                   string
	Development               bool
	PublicOrigin              string
	TrustedProxies            []string
	SessionIdleTimeout        time.Duration
	LoginMaxAttempts          int
	LoginLockoutDuration      time.Duration
	WebSocketCheckInterval    time.Duration
	AgentOfflineTimeout       time.Duration
	AgentSweepInterval        time.Duration
	FileTransferLimit         int64
	NonMetricHistoryRetention time.Duration
	HistoryRetentionInterval  time.Duration
	Now                       func() time.Time
}

type Server struct {
	shareUploadSlots           chan struct{}
	shareLimiter               *loginLimiter
	shareBlobMu                sync.Mutex
	shareMu                    sync.Mutex
	countries                  *geolocation.Resolver
	domains                    *domains.Store
	feeds                      *feeds.Store
	guestMu                    sync.Mutex
	guestSlots                 chan struct{}
	guestLimiter               *guestLimiter
	guestCache                 *guestDisplay
	guestPolicy                guest.Settings
	managementAdmission        *managementAdmission
	agentRequestSlots          chan struct{}
	agentChannelSlots          chan struct{}
	jsonReadTimeout            time.Duration
	transferReadTimeout        time.Duration
	httpChannelsMu             sync.Mutex
	httpChannels               map[string]*httpAgentChannel
	updateInvoke               func(context.Context, update.RPC) (update.Response, error)
	version                    string
	assets                     http.Handler
	index                      []byte
	store                      *storage.Store
	readBrowserSession         *sql.Stmt
	commandSpoolByID           *sql.Stmt
	commandSpoolByKey          *sql.Stmt
	commandSpoolKeys           *commandSpoolIndex
	sessionRefreshMu           sync.Mutex
	sessionRefreshes           map[sessionRefreshKey]struct{}
	dataDir                    string
	development                bool
	publicOrigin               string
	trusted                    []*net.IPNet
	idleTimeout                time.Duration
	limiter                    *loginLimiter
	passwordSlots              chan struct{}
	websocketCheckInterval     time.Duration
	now                        func() time.Time
	csrfKey                    []byte
	guestIDKey                 []byte
	loginVerifiedHook          func()
	passwordChangeVerifiedHook func()
	hashSetupPassword          func(string) ([]byte, []byte, error)
	agents                     *agents.Repository
	metrics                    *coremetrics.Store
	history                    *corehistory.Store
	historyWriter              *corehistory.BatchWriter
	commandAudit               *audit.BatchWriter
	commandQueueReady          chan struct{}
	commandQueueResults        chan retainedCommandResult
	dashboardPreferences       *dashboard.Repository
	tasks                      *coretasks.Store
	composeProjects            *corecompose.Store
	composeContentMu           sync.Mutex
	composeContents            map[string]pendingComposeContent
	fileContentMu              sync.Mutex
	fileContents               map[string]pendingFileContent
	fileTransferMu             sync.Mutex
	fileTransferRuns           map[string]*coreFileTransferRun
	interruptedPeerTransfers   map[string]struct{}
	fileRsyncRelays            map[string]*coreRsyncRelay
	containerCreateMu          sync.Mutex
	containerCreateSpecs       map[string]pendingContainerCreateSpec
	imageAuthMu                sync.Mutex
	imageAuth                  map[string]pendingImageCredential
	tailscaleResolveMu         sync.Mutex
	probes                     *coreprobes.Store
	alerts                     *corealerts.Store
	alertSender                *corealerts.Sender
	dockerMu                   sync.Mutex
	docker                     *coredocker.Store
	dockerRestoreFailed        bool
	dockerRestoreFailedNodes   map[string]string
	agentOfflineTimeout        time.Duration
	agentSweepInterval         time.Duration
	agentConnectionsMu         sync.RWMutex
	agentConnections           map[string]*agentConnection
	agentConnectionsByNode     map[string]*agentConnection
	agentLifecycleMu           sync.Mutex
	agentClosing               bool
	agentContext               context.Context
	agentCancel                context.CancelFunc
	updateBackupChanges        chan struct{}
	agentWait                  sync.WaitGroup
	agentLeaseWatchers         map[string]*agentConnection
	containerStreamSlots       chan struct{}
	terminals                  *terminalStreamManager
	terminalSessionMu          sync.Mutex
	fileTransferLimit          int64
	catalogMu                  sync.Mutex
	catalogBody                []byte
	catalogETag                string
	nonMetricHistoryRetention  time.Duration
	historyRetentionInterval   time.Duration
	preferenceMigrator         *coreprefs.SQLiteMigrator
}

type session struct {
	Persistent  bool
	UserID      int64
	Role        string
	Username    string
	DisplayName string
	ID          string
	Digest      []byte
	CSRFDigest  []byte
	CreatedAt   time.Time
	LastSeenAt  time.Time
	UserAgent   string
	RemoteAddr  string
}

func New(version string, options Options) (*Server, error) {
	if options.DataDir == "" {
		return nil, errors.New("data directory is required")
	}
	if options.JSONReadTimeout == 0 {
		options.JSONReadTimeout = 15 * time.Second
	}
	if options.TransferReadTimeout == 0 {
		options.TransferReadTimeout = 30 * time.Minute
	}
	if options.MaxConcurrentRequests == 0 {
		options.MaxConcurrentRequests = 768
	}
	if options.JSONReadTimeout <= 0 || options.TransferReadTimeout <= 0 || options.MaxConcurrentRequests < 1 || options.MaxConcurrentRequests > 4096 {
		return nil, errors.New("invalid request resource limits")
	}
	if options.SessionIdleTimeout == 0 {
		options.SessionIdleTimeout = config.DefaultSessionIdleTimeout
	}
	if options.SessionIdleTimeout <= 0 || options.SessionIdleTimeout > 24*time.Hour {
		return nil, errors.New("session idle timeout must be greater than zero and no more than 24 hours")
	}
	if options.LoginMaxAttempts == 0 {
		options.LoginMaxAttempts = config.DefaultLoginMaxAttempts
	}
	if options.LoginMaxAttempts < 1 || options.LoginMaxAttempts > 100 {
		return nil, errors.New("login maximum attempts must be between 1 and 100")
	}
	if options.LoginLockoutDuration == 0 {
		options.LoginLockoutDuration = config.DefaultLoginLockoutDuration
	}
	if options.LoginLockoutDuration <= 0 || options.LoginLockoutDuration > 24*time.Hour {
		return nil, errors.New("login lockout duration must be greater than zero and no more than 24 hours")
	}
	if options.WebSocketCheckInterval == 0 {
		options.WebSocketCheckInterval = 10 * time.Second
	}
	if options.WebSocketCheckInterval <= 0 || options.WebSocketCheckInterval > 30*time.Second {
		return nil, errors.New("WebSocket session check interval must be between 0 and 30 seconds")
	}
	if options.AgentOfflineTimeout == 0 {
		options.AgentOfflineTimeout = time.Duration(protocol.OfflineAfterSeconds) * time.Second
	}
	if options.FileTransferLimit == 0 {
		options.FileTransferLimit = protocol.DefaultFileLimit
	}
	if options.FileTransferLimit < 1 || options.FileTransferLimit > protocol.MaxFileSize {
		return nil, errors.New("file transfer limit is outside the protocol hard limit")
	}
	if options.NonMetricHistoryRetention == 0 {
		options.NonMetricHistoryRetention = time.Duration(coreretention.DefaultDays) * 24 * time.Hour
	}
	if options.NonMetricHistoryRetention < 24*time.Hour || options.NonMetricHistoryRetention > time.Duration(coreretention.MaxDays)*24*time.Hour {
		return nil, errors.New("non-metric history retention must be between 1 and 3650 days")
	}
	if options.HistoryRetentionInterval == 0 {
		options.HistoryRetentionInterval = 6 * time.Hour
	}
	if options.HistoryRetentionInterval <= 0 || options.HistoryRetentionInterval > 24*time.Hour {
		return nil, errors.New("history retention interval must be positive and no greater than 24 hours")
	}
	if options.AgentOfflineTimeout <= 0 || options.AgentOfflineTimeout > 30*time.Second {
		return nil, errors.New("Agent offline timeout must be greater than zero and no more than 30 seconds")
	}
	if !options.Development && options.AgentOfflineTimeout != time.Duration(protocol.OfflineAfterSeconds)*time.Second {
		return nil, errors.New("Agent offline timeout override is accepted only in --dev mode")
	}
	if options.AgentSweepInterval == 0 {
		options.AgentSweepInterval = time.Second
	}
	if options.AgentSweepInterval <= 0 || options.AgentSweepInterval > options.AgentOfflineTimeout {
		return nil, errors.New("Agent offline sweep interval must be positive and no greater than its timeout")
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if err := config.ValidatePublicOrigin(options.PublicOrigin, options.Development); err != nil {
		return nil, err
	}
	trusted, err := config.ParseTrustedProxies(options.TrustedProxies)
	if err != nil {
		return nil, err
	}
	files, err := fs.Sub(webassets.Files, "dist")
	if err != nil {
		return nil, err
	}
	index, err := fs.ReadFile(files, "index.html")
	if err != nil {
		return nil, err
	}
	store, err := storage.Open(context.Background(), options.DataDir)
	if err != nil {
		return nil, err
	}
	if err := (guest.Store{DB: store.DB}).PruneUnavailable(context.Background()); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("prune unavailable guest resources: %w", err)
	}
	agentRepository, err := agents.NewRepository(context.Background(), store.DB, store.Reader(), options.Now)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	s := &Server{
		guestSlots:                make(chan struct{}, 4),
		guestLimiter:              newGuestLimiter(options.Now),
		version:                   version,
		updateInvoke:              options.UpdateInvoke,
		assets:                    newAssetHandler(files),
		index:                     index,
		store:                     store,
		sessionRefreshes:          make(map[sessionRefreshKey]struct{}),
		managementAdmission:       newManagementAdmission(options.MaxConcurrentRequests),
		agentRequestSlots:         make(chan struct{}, maxConcurrentAgentRequests),
		agentChannelSlots:         make(chan struct{}, maxConcurrentAgentChannels),
		jsonReadTimeout:           options.JSONReadTimeout,
		transferReadTimeout:       options.TransferReadTimeout,
		dataDir:                   store.Dir,
		development:               options.Development,
		publicOrigin:              strings.TrimSuffix(options.PublicOrigin, "/"),
		trusted:                   trusted,
		idleTimeout:               options.SessionIdleTimeout,
		limiter:                   newLoginLimiter(options.LoginMaxAttempts, options.LoginLockoutDuration, options.Now),
		passwordSlots:             make(chan struct{}, 2),
		websocketCheckInterval:    options.WebSocketCheckInterval,
		now:                       options.Now,
		hashSetupPassword:         auth.HashPassword,
		agents:                    agentRepository,
		metrics:                   coremetrics.NewStore(),
		commandQueueReady:         make(chan struct{}, 1),
		commandQueueResults:       make(chan retainedCommandResult, 64),
		countries:                 geolocation.New(),
		history:                   &corehistory.Store{DB: store.DB, Reader: store.Reader()},
		dashboardPreferences:      &dashboard.Repository{DB: store.DB, Now: options.Now},
		docker:                    coredocker.NewStore(),
		imageAuth:                 make(map[string]pendingImageCredential),
		composeContents:           make(map[string]pendingComposeContent),
		fileContents:              make(map[string]pendingFileContent),
		fileTransferRuns:          make(map[string]*coreFileTransferRun),
		fileRsyncRelays:           make(map[string]*coreRsyncRelay),
		containerCreateSpecs:      make(map[string]pendingContainerCreateSpec),
		agentOfflineTimeout:       options.AgentOfflineTimeout,
		agentSweepInterval:        options.AgentSweepInterval,
		agentConnections:          make(map[string]*agentConnection),
		agentConnectionsByNode:    make(map[string]*agentConnection),
		agentLeaseWatchers:        make(map[string]*agentConnection),
		containerStreamSlots:      make(chan struct{}, 64),
		terminals:                 newTerminalStreamManager(),
		fileTransferLimit:         options.FileTransferLimit,
		nonMetricHistoryRetention: options.NonMetricHistoryRetention,
		historyRetentionInterval:  options.HistoryRetentionInterval,
		preferenceMigrator:        coreprefs.NewSQLiteMigrator(store.DB),
	}
	s.composeProjects, err = corecompose.NewStore(store.DB, corecompose.Options{Now: options.Now})
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("initialize Compose project registry: %w", err)
	}
	s.tasks, err = coretasks.New(store.DB, coretasks.Options{Now: options.Now})
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("initialize durable Core task store: %w", err)
	}
	if err := s.tasks.RecoverLocalTasks(context.Background()); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("recover interrupted Core-local tasks: %w", err)
	}
	s.interruptedPeerTransfers, err = s.tasks.InFlightPeerTransferIDs(context.Background())
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("identify interrupted peer transfers: %w", err)
	}
	s.probes = coreprobes.New(store.DB, options.Now)
	alertKey, err := loadOrCreateAlertEncryptionKey(store.Dir)
	if err != nil {
		log.Printf("NodeDance alerts unavailable; Core management remains active: %v", err)
	} else {
		alerts, alertErr := corealerts.NewStore(store.DB, alertKey, options.Now)
		if alertErr == nil {
			alertErr = alerts.RecoverDeliveries(context.Background())
		}
		if alertErr != nil {
			log.Printf("NodeDance alerts unavailable; Core management remains active: %v", alertErr)
		} else {
			s.alerts = alerts
			s.alertSender = corealerts.NewSender()
		}
	}
	s.csrfKey, err = loadOrCreateSigningKey(store.Dir)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	guestKey := hmac.New(sha256.New, s.csrfKey)
	guestKey.Write([]byte("NodeDance guest pseudonym key"))
	s.guestIDKey = guestKey.Sum(nil)
	if err := s.ensureSetupState(); err != nil {
		_ = store.Close()
		return nil, err
	}
	if err := s.history.Cleanup(context.Background(), options.Now()); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("clean expired metric history: %w", err)
	}
	if _, err := coreretention.Cleanup(context.Background(), store.DB, options.Now(), options.NonMetricHistoryRetention); err != nil {
		log.Printf("NodeDance non-metric history retention cleanup failed: %v", err)
	}
	if err := s.agents.MarkAllOffline(context.Background()); err != nil {
		_ = store.Close()
		return nil, err
	}
	if err := s.probes.MarkAllNodesUnknown(context.Background(), options.Now()); err != nil {
		log.Printf("NodeDance service probe startup state could not be updated; Core management remains active: %v", err)
	}
	if err := s.probes.RecoverPending(context.Background(), options.Now()); err != nil {
		log.Printf("NodeDance pending service probes could not be recovered; Core management remains active: %v", err)
	}
	savedDocker, err := loadDockerNodes(context.Background(), store.DB)
	if err != nil {
		s.dockerRestoreFailed = true
		log.Printf("NodeDance persisted Docker state could not be restored; Core management remains active: %v", err)
	} else {
		s.dockerRestoreFailedNodes = make(map[string]string)
		for _, saved := range savedDocker {
			if err := s.docker.RestoreStale(saved); err != nil {
				s.dockerRestoreFailedNodes[saved.Identity.NodeID] = "docker_node_state_restore_failed"
				log.Printf("NodeDance persisted Docker state for node %s could not be restored: %v", saved.Identity.NodeID, err)
			}
		}
	}
	certificateKey, err := loadOrCreateCertificateEncryptionKey(store.Dir)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	s.domains, err = domains.New(store.DB, s.now, options.CertificateIssuer, certificateKey)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	if err := s.domains.Recover(context.Background()); err != nil {
		_ = store.Close()
		return nil, err
	}
	if err := s.shareStore().Init(context.Background()); err != nil {
		_ = store.DB.Close()
		return nil, err
	}
	s.feeds = feeds.New(store.DB, s.now)
	if err := s.feeds.Recover(context.Background()); err != nil {
		log.Printf("NodeDance subscription recovery failed: %v", err)
		s.feeds = nil
	}
	s.readBrowserSession, err = store.Reader().PrepareContext(context.Background(), readBrowserSessionSQL)
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("prepare browser session query: %w", err)
	}
	for statement, query := range map[**sql.Stmt]string{&s.commandSpoolByID: queuedViewByID, &s.commandSpoolByKey: queuedViewByKey} {
		*statement, err = store.Reader().PrepareContext(context.Background(), query)
		if err != nil {
			_ = store.Close()
			return nil, fmt.Errorf("prepare command state query: %w", err)
		}
	}
	s.commandSpoolKeys, err = loadCommandSpoolIndex(context.Background(), store.Reader())
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("load durable command keys: %w", err)
	}
	s.agentContext, s.agentCancel = context.WithCancel(context.Background())
	s.shareUploadSlots = make(chan struct{}, 4)
	s.shareLimiter = newLoginLimiter(10, 10*time.Minute, s.now)
	s.startShareCleanup()
	s.agentWait.Add(1)
	go s.runBackgroundWorker("domains", func() {
		s.domains.Run(s.agentContext, func(ctx context.Context, id, payload string) error {
			if s.alerts == nil || s.alertSender == nil {
				return errors.New("notifications are unavailable")
			}
			c, secret, e := s.alerts.NotificationChannel(ctx, id)
			if e != nil {
				return e
			}
			raw, e := json.Marshal(corealerts.Notification{Event: "certificate_expiry", Message: payload, OccurredAt: time.Now().UTC()})
			if e != nil {
				return e
			}
			_, e = s.alertSender.Send(ctx, c, secret, string(raw))
			return e
		})
	})

	if s.feeds != nil {
		s.agentWait.Add(1)
		go s.runBackgroundWorker("feeds", func() {
			s.feeds.Run(s.agentContext, func(ctx context.Context, id, payload string) error {
				if s.alerts == nil || s.alertSender == nil {
					return errors.New("notifications are unavailable")
				}
				c, secret, e := s.alerts.NotificationChannel(ctx, id)
				if e != nil {
					return e
				}
				_, e = s.alertSender.Send(ctx, c, secret, payload)
				return e
			})
		})
	}
	s.agentWait.Add(1)
	go s.runBackgroundWorker("agent-offline-sweeper", s.agentOfflineSweeper)
	s.agentWait.Add(1)
	go s.runBackgroundWorker("agent-heartbeat-writer", func() { s.agents.RunHeartbeatWriter(s.agentContext) })
	s.agentWait.Add(1)
	go s.runBackgroundWorker("command-queue", s.runQueuedCommands)
	s.agentWait.Add(1)
	go s.runBackgroundWorker("command-queue-retention", s.runQueuedCommandRetention)
	s.agentWait.Add(1)
	go s.runBackgroundWorker("history-retention", s.historyRetentionWorker)
	s.updateBackupChanges = make(chan struct{}, 1)
	s.agentWait.Add(1)
	go s.runBackgroundWorker("update-backup-retention", s.runUpdateBackupRetention)
	s.historyWriter = corehistory.NewBatchWriter(*s.history)
	s.agentWait.Add(1)
	go s.runBackgroundWorker("history-writer", func() { s.historyWriter.Run(s.agentContext) })
	s.commandAudit = audit.NewBatchWriter(store.DB)
	s.agentWait.Add(1)
	go s.runBackgroundWorker("command-audit-writer", func() { s.commandAudit.Run(s.agentContext) })
	s.agentWait.Add(1)
	go s.runBackgroundWorker("service-probes", s.serviceProbeScheduler)
	if s.alerts != nil {
		s.agentWait.Add(1)
		go s.runBackgroundWorker("alert-evaluation", s.alertEvaluationScheduler)
		s.agentWait.Add(1)
		go s.runBackgroundWorker("alert-delivery", s.alertDeliveryScheduler)
	}
	return s, nil
}

func (s *Server) runBackgroundWorker(name string, loop func()) {
	defer s.agentWait.Done()
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("NodeDance background worker %s panicked: %v\n%s", name, recovered, debug.Stack())
		}
	}()
	loop()
}

func (s *Server) historyRetentionWorker() {
	ticker := time.NewTicker(s.historyRetentionInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.agentContext.Done():
			return
		case <-ticker.C:
			if err := s.history.Cleanup(s.agentContext, s.now()); err != nil {
				log.Printf("NodeDance metric-history retention cleanup failed: %v", err)
			}
			if _, err := coreretention.Cleanup(s.agentContext, s.store.DB, s.now(), s.nonMetricHistoryRetention); err != nil {
				log.Printf("NodeDance non-metric history retention cleanup failed: %v", err)
			}
		}
	}
}

func (s *Server) Close() error {
	if s.terminals != nil {
		s.terminals.closeAll(s, "Core shutdown")
	}
	s.agentLifecycleMu.Lock()
	s.agentClosing = true
	if s.agentCancel != nil {
		s.agentCancel()
	}
	s.agentLifecycleMu.Unlock()
	s.agentConnectionsMu.Lock()
	for _, connection := range s.agentConnections {
		connection.close()
	}
	clear(s.agentConnections)
	clear(s.agentConnectionsByNode)
	s.agentConnectionsMu.Unlock()
	s.agentWait.Wait()
	s.clearAllImageCredentials()
	s.clearAllComposeContent()
	s.clearAllFileContent()
	s.clearAllContainerCreateSpecs()
	if s.agents != nil {
		_ = s.agents.MarkAllOffline(context.Background())
		_ = s.agents.Close()
	}
	if s.readBrowserSession != nil {
		_ = s.readBrowserSession.Close()
	}
	_ = s.commandSpoolByID.Close()
	_ = s.commandSpoolByKey.Close()
	return s.store.Close()
}

func (s *Server) SetupCredentialPath() (string, bool) {
	initialized, err := s.isInitialized()
	if err != nil || initialized {
		return "", false
	}
	path := setupCredentialPath(s.dataDir)
	if _, err := os.Stat(path); err != nil {
		return "", false
	}
	return path, true
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.setSecurityHeaders(w)
	if s.domains != nil && s.domains.HTTPChallenge(w, r) {
		return
	}
	operation, known := control.MatchRoute(r.Method, r.URL.Path)
	if r.Body != nil && r.ContentLength != 0 {
		duration := s.jsonReadTimeout
		if known && (operation.Transport == "upload" || operation.Transport == "multipart") {
			duration = s.transferReadTimeout
		}
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(duration))
	}
	var releaseAgentRequest func()
	if isAgentChannelPath(r.URL.Path) {
		releaseAgentRequest = s.admitAgentRequest(w)
		if releaseAgentRequest == nil {
			return
		}
		defer releaseAgentRequest()
	} else if r.URL.Path != "/api/v1/health" {
		kind := managementKind(r.Method, operation.Name)
		if message := s.managementAdmission.acquire(r, kind); message != "" {
			s.managementAdmission.reject(w, r, kind, message)
			return
		}
		defer s.managementAdmission.release(kind)
	}
	if known {
		if name, err := operation.ValidateHeaders(r.Header); err != nil {
			w.Header().Set("Connection", "close")
			http.Error(w, name+": "+err.Error(), http.StatusBadRequest)
			return
		}
	}
	if releaseAgentRequest != nil {
		if r.URL.Path == "/ws/v1/agent" {
			s.handleAgentWebSocket(w, r, releaseAgentRequest)
		} else {
			s.handleHTTPAgentChannel(w, r, releaseAgentRequest)
		}
		return
	}

	switch r.URL.Path {
	case "/api/v1/operations":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, etag := s.operationCatalogBody()
		if etag != "" {
			w.Header().Set("ETag", etag)
			w.Header().Set("Cache-Control", "no-cache")
			if matchesETag(r.Header.Get("If-None-Match"), etag) {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
			return
		}
		catalog := control.Describe()
		for i := range catalog.Operations {
			if catalog.Operations[i].Name == "files.upload" || catalog.Operations[i].Name == "share-requests.upload" || catalog.Operations[i].Name == "shares.upload" {
				catalog.Operations[i].Upload.MaxBytes = s.fileTransferLimit
			}
		}
		writeJSON(w, http.StatusOK, catalog)
		return
	case "/api/v1/protocol":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, protocol.Describe())
		return
	case "/api/v1/health":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": s.version})
		return
	case "/api/v1/auth/csrf":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleCSRFIssue(w, r)
		return
	case "/api/v1/auth/setup/status":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleSetupStatus(w)
		return
	case "/api/v1/auth/setup":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !s.validOrigin(r) || !s.validCSRFCookie(r, nil) {
			http.Error(w, "request rejected", http.StatusForbidden)
			return
		}
		s.handleSetup(w, r)
		return
	case "/api/v1/auth/login":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !s.validOrigin(r) {
			http.Error(w, "sign-in origin is not allowed", http.StatusForbidden)
			return
		}
		current, _ := s.authenticateRequest(w, r, false)
		if !s.validCSRFCookie(r, current) {
			w.Header().Set("X-Error-Code", "login_csrf")
			http.Error(w, "sign-in security token expired or changed", http.StatusForbidden)
			return
		}
		s.signIn(w, r, current)
		return
	case "/api/v1/public/guest", "/api/v1/public/guest/display":
		s.handleGuestPublic(w, r)
		return
	case "/api/v1/public/appearance":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handlePublicAppearance(w, r.Context())
		return
	case "/api/v1/public/appearance/avatar", "/api/v1/public/appearance/background":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handlePublicImage(w, r)
		return
	case "/api/v1/agents/enroll":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleAgentEnroll(w, r)
		return
	case "/api/v1/agents/identity":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleAgentIdentity(w, r)
		return
	case update.AgentBackupSettingsPath:
		s.handleAgentBackupSettings(w, r)
		return
	case protocol.FileChunkDataRoute:
		s.handleFileChunkData(w, r)
		return
	case protocol.FileRsyncDataRoute:
		s.handleFileRsyncData(w, r)
		return
	case "/ws/v1/streams/logs", "/ws/v1/streams/stats":
		s.handleContainerStreamWebSocket(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/public/share-requests/") {
		s.handlePublicShareRequests(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/public/shares/") {
		s.handlePublicShares(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/ws/") {
		s.handleWebSocket(w, r, operation, known)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		current, ok := s.authenticateRequest(w, r, !isMetricsTelemetryRead(r))
		if !ok {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if isUnsafeMethod(r.Method) && (!s.validOrigin(r) || !s.validCSRFCookie(r, current)) {
			http.Error(w, "request rejected", http.StatusForbidden)
			return
		}
		if current.Role != "administrator" && (!known || operation.RequiredRole == "administrator") {
			http.Error(w, "permission denied", http.StatusForbidden)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), accountContextKey{}, current.UserID))
		s.handlePrivateAPI(w, r, current)
		return
	}
	if r.URL.Path == "/" || r.URL.Path == "/login" || r.URL.Path == "/settings" || strings.HasPrefix(r.URL.Path, "/s/") || strings.HasPrefix(r.URL.Path, "/r/") {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == "/settings" {
			if _, ok := s.authenticateRequest(w, r, false); !ok {
				http.Redirect(w, r, "/login", http.StatusSeeOther)
				return
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(s.index)
		}
		return
	}
	if strings.Contains(r.URL.Path, "..") {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Path == "/vendor/elfinder-commands/" {
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Content-Security-Policy", strings.Replace(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'", "frame-ancestors 'self'", 1))
	}
	s.assets.ServeHTTP(w, r)
}

func (s *Server) serviceProbeScheduler() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if err := s.dispatchDueServiceProbes(s.agentContext); err != nil {
			if s.agentContext.Err() != nil {
				return
			}
			log.Printf("NodeDance service probe scheduler failed; retrying: %v", err)
		}
		select {
		case <-s.agentContext.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) dispatchDueServiceProbes(ctx context.Context) error {
	now := s.now().UTC()
	if err := s.probes.ExpirePending(ctx, now); err != nil {
		return err
	}
	due, err := s.probes.Due(ctx, now, 64)
	if err != nil {
		return err
	}
	for _, candidate := range due {
		connection := s.agentConnectionForNode(candidate.NodeID)
		if connection == nil {
			if err := s.probes.MarkNodeUnknown(ctx, candidate.NodeID, now); err != nil {
				return err
			}
			continue
		}
		generation := connection.generation
		config, run, claimed, err := s.probes.Claim(ctx, candidate.ID, generation, now)
		if err != nil {
			return err
		}
		if !claimed {
			continue
		}
		unknown := func(code string) error {
			return s.probes.Complete(ctx, protocol.ProbeReport{ProbeID: run.ProbeID, RunID: run.RunID,
				NodeID: run.NodeID, Status: protocol.ProbeResultUnknown, ErrorCode: code}, generation, s.now())
		}
		if !connection.capabilityEnabled(protocol.CapabilityProbes) {
			if err := unknown("capability_unavailable"); err != nil && !errors.Is(err, coreprobes.ErrRunState) {
				return err
			}
			continue
		}
		dispatch := protocol.ProbeDispatch{ProbeID: config.ID, RunID: run.RunID, NodeID: config.NodeID,
			IPFamily: config.IPFamily, Kind: config.Kind, Target: config.Target, ExpectedHTTPStatus: config.ExpectedHTTPStatus,
			IntervalSeconds: config.IntervalSeconds, TimeoutSeconds: config.TimeoutSeconds}
		payload, err := json.Marshal(dispatch)
		if err != nil {
			return err
		}
		command := protocol.Envelope{Version: protocol.CurrentVersion, Type: protocol.TypeProbeDispatch,
			Generation: generation, RequestID: run.RunID, Payload: payload}
		select {
		case connection.commands <- command:
		default:
			if err := unknown("dispatch_unavailable"); err != nil && !errors.Is(err, coreprobes.ErrRunState) {
				return err
			}
		}
	}
	return nil
}

func (s *Server) agentConnectionForNode(nodeID string) *agentConnection {
	s.agentConnectionsMu.RLock()
	connection := s.agentConnectionsByNode[nodeID]
	s.agentConnectionsMu.RUnlock()
	return connection
}

func isMetricsTelemetryRead(r *http.Request) bool {
	if r == nil || r.Method != http.MethodGet {
		return false
	}
	if r.URL.Path == "/api/v1/feeds" || strings.HasPrefix(r.URL.Path, "/api/v1/feeds/") {
		return true
	}
	if r.URL.Path == "/api/v1/alerts" || strings.HasPrefix(r.URL.Path, "/api/v1/alerts/") {
		return true
	}
	if r.URL.Path == "/api/v1/nodes" {
		return true
	}
	if _, _, ok := dockerRoute(r.URL.Path); ok {
		return true
	}
	if !strings.HasPrefix(r.URL.Path, "/api/v1/nodes/") || !strings.HasSuffix(r.URL.Path, "/metrics") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/nodes/"), "/")
	return len(parts) == 2 && parts[1] == "metrics" && validUUID(parts[0])
}

func (s *Server) setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self' ws: wss:; object-src 'none'; base-uri 'self'; frame-ancestors 'none'")
	w.Header().Set("Cache-Control", "no-store")
}

func isUnsafeMethod(method string) bool {
	return method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions
}

func (s *Server) operationCatalogBody() ([]byte, string) {
	s.catalogMu.Lock()
	defer s.catalogMu.Unlock()
	if s.catalogBody != nil {
		return s.catalogBody, s.catalogETag
	}
	catalog := control.Describe()
	for i := range catalog.Operations {
		if catalog.Operations[i].Name == "files.upload" || catalog.Operations[i].Name == "share-requests.upload" || catalog.Operations[i].Name == "shares.upload" {
			catalog.Operations[i].Upload.MaxBytes = s.fileTransferLimit
		}
	}
	body, err := json.Marshal(catalog)
	if err != nil {
		return nil, ""
	}
	sum := sha256.Sum256(body)
	s.catalogBody = body
	s.catalogETag = "\"" + hex.EncodeToString(sum[:]) + "\""
	return s.catalogBody, s.catalogETag
}

func matchesETag(header, etag string) bool {
	for _, candidate := range strings.Split(header, ",") {
		if candidate = strings.TrimSpace(candidate); candidate == "*" || strings.TrimPrefix(candidate, "W/") == etag {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

type assetHandler struct {
	files  http.Handler
	source fs.FS
	etags  map[string]string
}

var gzipAssets = map[string]bool{".js": true, ".css": true, ".svg": true, ".json": true, ".txt": true, ".html": true}

func newAssetHandler(source fs.FS) *assetHandler {
	handler := &assetHandler{files: http.FileServer(http.FS(source)), source: source, etags: make(map[string]string)}
	_ = fs.WalkDir(source, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || strings.HasSuffix(name, ".gz") {
			return nil
		}
		data, err := fs.ReadFile(source, name)
		if err != nil {
			return nil
		}
		digest := sha256.Sum256(data)
		handler.etags["/"+name] = `"` + hex.EncodeToString(digest[:16]) + `"`
		return nil
	})
	return handler
}

func (h *assetHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, ".gz") {
		http.NotFound(w, r)
		return
	}
	extension := strings.ToLower(path.Ext(r.URL.Path))
	if gzipAssets[extension] {
		w.Header().Set("Vary", "Accept-Encoding")
	}
	if strings.HasPrefix(r.URL.Path, "/assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else if etag, ok := h.etags[r.URL.Path]; ok {
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	if gzipAssets[extension] && acceptsGzip(r.Header.Get("Accept-Encoding")) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		if compressed, err := h.source.Open(name + ".gz"); err == nil {
			if seeker, ok := compressed.(io.ReadSeeker); ok {
				w.Header().Set("Content-Encoding", "gzip")
				trimmed := r.Clone(r.Context())
				trimmed.Header.Del("Range")
				http.ServeContent(w, trimmed, name, time.Time{}, seeker)
				compressed.Close()
				return
			}
			compressed.Close()
		}
	}
	h.files.ServeHTTP(w, r)
}

func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		token, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(token, "gzip") {
			continue
		}
		for _, param := range strings.Split(params, ";") {
			name, value, _ := strings.Cut(strings.TrimSpace(param), "=")
			if strings.EqualFold(name, "q") {
				quality, _ := strconv.ParseFloat(value, 64)
				return quality > 0
			}
		}
		return true
	}
	return false
}

var _ http.Handler = (*Server)(nil)

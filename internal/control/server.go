package control

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/TorstenDittmann/orch/gen/orch/v1alpha1/orchv1alpha1connect"
	clusterctl "github.com/TorstenDittmann/orch/internal/cluster"
	"github.com/TorstenDittmann/orch/internal/images"
	"github.com/TorstenDittmann/orch/internal/security"
	"github.com/TorstenDittmann/orch/internal/store"
)

const maxHTTPBodyBytes = maxManifestBytes + 64<<10
const maxAgentMessageBytes = 20 << 20

type Options struct {
	DataDir string
	Listen  string
	// AdminSocket, when set, also serves the administrator API on a local
	// unix socket authorized by filesystem permissions instead of mTLS.
	AdminSocket   string
	Now           func() time.Time
	ImageResolver ImageResolver
	// BackupKeep is how many daily backups to keep in DATA_DIR/backups. Zero
	// keeps DefaultBackupKeep; a negative value turns automatic backups off.
	BackupKeep int

	// GitHubKeysURL replaces GitHub's Actions signing key set; tests only.
	GitHubKeysURL string

	// MCPListen, when set, serves the remote MCP gateway on this loopback
	// address for the ingress on the controller's host (DefaultMCPListen).
	MCPListen string
	// MCP answers remote MCP requests; without it the gateway still
	// authorizes connections but serves no tools.
	MCP MCPRunner
	// Warn reports problems that do not stop the controller.
	Warn func(string)
}

type Server struct {
	listener        net.Listener
	http            *http.Server
	admin           *http.Server
	adminDone       chan struct{}
	mcp             *http.Server
	mcpListener     net.Listener
	mcpDone         chan struct{}
	state           *store.Store
	sessions        *sessionManager
	lock            *dataLock
	serveDone       chan struct{}
	serveErr        error
	shutdownOnce    sync.Once
	shutdownDone    chan struct{}
	shutdownErr     error
	reconcileCancel context.CancelFunc
	reconcileDone   chan struct{}
	backupDone      chan struct{}
	upgradesDone    chan struct{}
	imagesDone      chan struct{}
	uploadsDone     chan struct{}
	autoscaleDone   chan struct{}
	previewsDone    chan struct{}
	notifyDone      chan struct{}
	identityDone    chan struct{}
	alertsDone      chan struct{}
	offsiteDone     chan struct{}
}

// Start validates initialized state and identity, acquires controller
// ownership, and starts serving HTTPS.
func Start(ctx context.Context, options Options) (*Server, error) {
	dataDir, err := normalizeDataDir(options.DataDir)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(options.Listen) == "" {
		return nil, fmt.Errorf("listen address is required")
	}
	lock, err := acquireDataLock(dataDir)
	if err != nil {
		return nil, err
	}
	fail := func(openErr error, state *store.Store, listener net.Listener) (*Server, error) {
		if listener != nil {
			_ = listener.Close()
		}
		if state != nil {
			_ = state.Close()
		}
		_ = lock.Close()
		return nil, openErr
	}
	state, err := store.OpenInitialized(ctx, filepath.Join(dataDir, clusterctl.DatabaseFilename))
	if err != nil {
		return fail(fmt.Errorf("open initialized controller state: %w", err), nil, nil)
	}
	cluster, err := state.Cluster(ctx)
	if err != nil {
		return fail(fmt.Errorf("read controller cluster: %w", err), state, nil)
	}
	administratorNotBefore, err := state.AdministratorNotBefore(ctx)
	if err != nil {
		return fail(err, state, nil)
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	credentials, err := clusterctl.LoadControllerCredentials(dataDir, cluster, now())
	if err != nil {
		return fail(err, state, nil)
	}
	identity := newControllerIdentity(credentials, now, renewControllerLeafIn(dataDir, cluster))
	secretKeyPath := filepath.Join(dataDir, clusterctl.SecretKeyFilename)
	storedSecretFingerprint, err := state.SecretKeyFingerprint(ctx)
	if err != nil {
		return fail(fmt.Errorf("read controller secret key metadata: %w", err), state, nil)
	}
	var secretBox *security.SecretBox
	if storedSecretFingerprint != "" {
		secretBox, err = security.LoadSecretBox(secretKeyPath, nil)
	} else {
		secretBox, _, err = security.LoadOrCreateSecretBox(secretKeyPath, nil)
	}
	if err != nil {
		return fail(fmt.Errorf("load controller secret key: %w", err), state, nil)
	}
	if err := state.EnsureSecretKeyFingerprint(ctx, secretBox.Fingerprint(), now()); err != nil {
		return fail(fmt.Errorf("validate controller secret key: %w", err), state, nil)
	}
	// A volume move lives inside one request, so none survives a restart;
	// the services it held start on their old nodes again.
	if err := state.CancelVolumeMoves(ctx); err != nil {
		return fail(err, state, nil)
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", options.Listen)
	if err != nil {
		return fail(fmt.Errorf("listen on %s: %w", options.Listen, err), state, nil)
	}
	sessions := newSessionManager(now)
	implementation := newService(state, cluster, credentials.CACertificatePEM, credentials.CAPrivateKeyPEM, secretBox, sessions, now)
	implementation.imageResolver = options.ImageResolver
	uploads, err := images.OpenStore(filepath.Join(dataDir, "images"), now)
	if err != nil {
		return fail(err, state, listener)
	}
	implementation.uploads = uploads
	keep := options.BackupKeep
	if keep == 0 {
		keep = DefaultBackupKeep
	}
	if keep > 0 {
		implementation.backups = newBackupScheduler(state, dataDir, keep, now)
	}
	implementation.offsite = newOffsiteBackups(implementation, dataDir, keep)
	if implementation.backups != nil {
		implementation.backups.written = implementation.offsite.kick
	}
	reconciler := NewReconciler(state, cluster, now, sessions.PublishAssignment)
	reconciler.secretBox = secretBox
	reconciler.sessions = sessions
	implementation.reconciler = reconciler
	implementation.autoscaler = newAutoscaler(state, reconciler.Reconcile, sessions.Connected, now)
	enrollmentImplementation := newEnrollmentService(state, cluster, credentials.CACertificatePEM, credentials.CAPrivateKeyPEM, now)
	enrollmentImplementation.reconciler = reconciler
	upgrades := newAgentUpgrades(sessions, dataDir, now)
	implementation.upgrades = upgrades
	agentImplementation := &agentService{state: state, sessions: sessions, reconciler: reconciler, now: now,
		caPEM: append([]byte(nil), credentials.CACertificatePEM...), caKey: append([]byte(nil), credentials.CAPrivateKeyPEM...), random: rand.Reader,
		upgrades: upgrades, autoscaler: implementation.autoscaler}
	path, handler := orchv1alpha1connect.NewControlServiceHandler(
		implementation,
		connect.WithReadMaxBytes(maxHTTPBodyBytes),
		connect.WithSendMaxBytes(maxHTTPBodyBytes),
	)
	mux := http.NewServeMux()
	mux.Handle(path, authenticateAdministrator(cluster.ID, administratorNotBefore, implementation.administrators.observe(now, http.MaxBytesHandler(handler, maxHTTPBodyBytes))))
	adminMux := http.NewServeMux()
	adminMux.Handle(path, authenticateLocalAdministrator(http.MaxBytesHandler(handler, maxHTTPBodyBytes)))
	// An image upload streams many messages, so only each message is bounded.
	mux.Handle(orchv1alpha1connect.ControlServiceUploadImageProcedure, authenticateAdministrator(cluster.ID, administratorNotBefore, implementation.administrators.observe(now, idleUploads(handler))))
	adminMux.Handle(orchv1alpha1connect.ControlServiceUploadImageProcedure, authenticateLocalAdministrator(idleUploads(handler)))
	adminMux.HandleFunc("/healthz", healthHandler)
	// /metrics needs the same credentials as the administrator API: an
	// administrator certificate on the HTTPS port, or access to the socket.
	metrics := implementation.metricsHandler(identity.NotAfter)
	mux.Handle("/metrics", authenticateAdministrator(cluster.ID, administratorNotBefore, metrics))
	adminMux.Handle("/metrics", authenticateLocalAdministrator(metrics))
	enrollmentPath, enrollmentHandler := orchv1alpha1connect.NewEnrollmentServiceHandler(
		enrollmentImplementation,
		connect.WithReadMaxBytes(64<<10),
		connect.WithSendMaxBytes(64<<10),
	)
	mux.Handle(enrollmentPath, unauthenticatedRequest(http.MaxBytesHandler(enrollmentHandler, 64<<10)))
	credentialImplementation := newCredentialService(state, cluster, credentials.CACertificatePEM, credentials.CAPrivateKeyPEM, now)
	if options.GitHubKeysURL != "" {
		credentialImplementation.github.jwksURL = options.GitHubKeysURL
	}
	credentialPath, credentialHandler := orchv1alpha1connect.NewCredentialServiceHandler(
		credentialImplementation,
		connect.WithReadMaxBytes(64<<10),
		connect.WithSendMaxBytes(64<<10),
	)
	mux.Handle(credentialPath, unauthenticatedRequest(http.MaxBytesHandler(credentialHandler, 64<<10)))
	agentPath, agentHandler := orchv1alpha1connect.NewAgentServiceHandler(
		agentImplementation,
		connect.WithReadMaxBytes(maxAgentMessageBytes),
		connect.WithSendMaxBytes(maxAgentMessageBytes),
	)
	mux.Handle(agentPath, authenticateAgent(cluster.ID, state, agentHandler))
	// Agents pull uploaded images from the controller like from a registry.
	mux.Handle("/v2/", authenticateAgent(cluster.ID, state, requireAgentHTTP(uploads.RegistryHandler())))
	mux.HandleFunc("/healthz", healthHandler)
	var mcpListener net.Listener
	if options.MCPListen != "" {
		host, _, splitErr := net.SplitHostPort(options.MCPListen)
		if address := net.ParseIP(host); splitErr != nil || address == nil || !address.IsLoopback() {
			return fail(fmt.Errorf("MCP listen address %q must be a loopback address and port", options.MCPListen), state, listener)
		}
		mcpListener, err = (&net.ListenConfig{}).Listen(ctx, "tcp", options.MCPListen)
		if err != nil {
			// Remote MCP is optional; a second controller on one host, as in
			// local development, simply goes without it.
			mcpListener = nil
			if options.Warn != nil {
				options.Warn(fmt.Sprintf("Not serving remote MCP: listen on %s: %v", options.MCPListen, err))
			}
		} else {
			implementation.mcp = newMCPGateway(state, now, options.MCP, handler)
		}
	}
	if err := reconciler.Reconcile(ctx); err != nil {
		if mcpListener != nil {
			_ = mcpListener.Close()
		}
		return fail(fmt.Errorf("reconcile initial assignment: %w", err), state, listener)
	}
	var adminListener net.Listener
	if options.AdminSocket != "" {
		adminListener, err = listenAdminSocket(ctx, options.AdminSocket)
		if err != nil {
			if mcpListener != nil {
				_ = mcpListener.Close()
			}
			return fail(err, state, listener)
		}
	}
	tlsConfig := &tls.Config{
		MinVersion:     tls.VersionTLS13,
		GetCertificate: identity.GetCertificate,
		ClientAuth:     tls.VerifyClientCertIfGiven,
		ClientCAs:      credentials.ClientCAs,
		NextProtos:     []string{"h2", "http/1.1"},
	}
	httpServer := &http.Server{
		Handler: mux, TLSConfig: tlsConfig,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       0,
		WriteTimeout:      0,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          log.New(io.Discard, "", 0),
		// Go's default 1 MiB receive window caps one upload at a window per
		// round trip: about 8 MB/s from a CI runner 120 ms away. These let an
		// image upload use the link.
		HTTP2: &http.HTTP2Config{
			MaxReceiveBufferPerStream:     16 << 20,
			MaxReceiveBufferPerConnection: 32 << 20,
		},
	}
	reconcileContext, reconcileCancel := context.WithCancel(ctx)
	server := &Server{
		listener: listener, http: httpServer, state: state, sessions: sessions, lock: lock,
		serveDone: make(chan struct{}), shutdownDone: make(chan struct{}),
		reconcileCancel: reconcileCancel, reconcileDone: make(chan struct{}), backupDone: make(chan struct{}),
		upgradesDone: make(chan struct{}), imagesDone: make(chan struct{}), uploadsDone: make(chan struct{}), previewsDone: make(chan struct{}), autoscaleDone: make(chan struct{}),
		notifyDone: make(chan struct{}), identityDone: make(chan struct{}), alertsDone: make(chan struct{}), offsiteDone: make(chan struct{}),
	}
	go func() {
		defer close(server.identityDone)
		identity.run(reconcileContext)
	}()
	go func() {
		defer close(server.notifyDone)
		newNotifier(state, secretBox, cluster.Name).run(reconcileContext)
	}()
	go func() {
		defer close(server.alertsDone)
		newClusterAlerts(implementation, identity.NotAfter).run(reconcileContext)
	}()
	go func() {
		defer close(server.upgradesDone)
		upgrades.run(reconcileContext)
	}()
	go func() {
		defer close(server.imagesDone)
		implementation.runImageUpdates(reconcileContext)
	}()
	go func() {
		defer close(server.uploadsDone)
		implementation.runUploadCollection(reconcileContext)
	}()
	go func() {
		defer close(server.previewsDone)
		implementation.runPreviewReaper(reconcileContext)
	}()
	go func() {
		defer close(server.autoscaleDone)
		implementation.autoscaler.run(reconcileContext)
	}()
	go func() {
		defer close(server.offsiteDone)
		implementation.offsite.run(reconcileContext)
	}()
	go func() {
		defer close(server.backupDone)
		if backups := implementation.backups; backups != nil {
			backups.run(reconcileContext)
		}
	}()
	if adminListener != nil {
		protocols := new(http.Protocols)
		protocols.SetHTTP1(true)
		protocols.SetUnencryptedHTTP2(true)
		server.admin = &http.Server{
			Handler: adminMux, Protocols: protocols,
			ReadHeaderTimeout: 5 * time.Second,
			IdleTimeout:       60 * time.Second,
			MaxHeaderBytes:    16 << 10,
			ErrorLog:          log.New(io.Discard, "", 0),
		}
		server.adminDone = make(chan struct{})
		go func() {
			defer close(server.adminDone)
			_ = server.admin.Serve(adminListener)
		}()
	}
	if mcpListener != nil {
		server.mcpListener = mcpListener
		server.mcp = &http.Server{
			Handler: implementation.mcp, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second,
			MaxHeaderBytes: 32 << 10, ErrorLog: log.New(io.Discard, "", 0),
		}
		server.mcpDone = make(chan struct{})
		go func() {
			defer close(server.mcpDone)
			_ = server.mcp.Serve(mcpListener)
		}()
	}
	go func() {
		defer close(server.reconcileDone)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-reconcileContext.Done():
				return
			case <-ticker.C:
				_ = reconciler.Reconcile(reconcileContext)
			}
		}
	}()
	go func() {
		defer close(server.serveDone)
		err := httpServer.ServeTLS(listener, "", "")
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			server.serveErr = err
		}
	}()
	return server, nil
}

// Serve starts a controller and blocks until cancellation or a serving error.
func Serve(ctx context.Context, options Options, ready func(net.Addr)) error {
	server, err := Start(ctx, options)
	if err != nil {
		return err
	}
	if ready != nil {
		ready(server.Addr())
	}
	select {
	case <-ctx.Done():
		shutdownContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return server.Shutdown(shutdownContext)
	case <-server.serveDone:
		serveErr := server.serveErr
		shutdownContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return errors.Join(serveErr, server.Shutdown(shutdownContext))
	}
}

func (server *Server) Addr() net.Addr {
	if server == nil || server.listener == nil {
		return nil
	}
	return server.listener.Addr()
}

// MCPAddr is where the remote MCP gateway listens, or nil when it is off.
func (server *Server) MCPAddr() net.Addr {
	if server == nil || server.mcpListener == nil {
		return nil
	}
	return server.mcpListener.Addr()
}

func (server *Server) Shutdown(ctx context.Context) error {
	if server == nil {
		return nil
	}
	server.shutdownOnce.Do(func() {
		defer close(server.shutdownDone)
		server.reconcileCancel()
		<-server.reconcileDone
		<-server.backupDone
		<-server.upgradesDone
		<-server.imagesDone
		<-server.uploadsDone
		<-server.autoscaleDone
		<-server.previewsDone
		<-server.notifyDone
		<-server.identityDone
		<-server.alertsDone
		<-server.offsiteDone
		server.sessions.Close()
		shutdownErr := server.http.Shutdown(ctx)
		if shutdownErr != nil {
			_ = server.http.Close()
		}
		if server.admin != nil {
			if err := server.admin.Shutdown(ctx); err != nil {
				_ = server.admin.Close()
			}
			<-server.adminDone
		}
		if server.mcp != nil {
			if err := server.mcp.Shutdown(ctx); err != nil {
				_ = server.mcp.Close()
			}
			<-server.mcpDone
		}
		<-server.serveDone
		server.shutdownErr = errors.Join(shutdownErr, server.serveErr, server.state.Close(), server.lock.Close())
	})
	<-server.shutdownDone
	return server.shutdownErr
}

func normalizeDataDir(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("data directory is required")
	}
	absolute, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("resolve data directory: %w", err)
	}
	absolute = filepath.Clean(absolute)
	if filepath.Dir(absolute) == absolute {
		return "", fmt.Errorf("data directory cannot be a filesystem root")
	}
	info, err := os.Lstat(absolute)
	if err != nil {
		return "", fmt.Errorf("inspect data directory: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("data path is not a directory: %s", absolute)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("data directory permissions %04o allow group or world access", info.Mode().Perm())
	}
	databasePath := filepath.Join(absolute, clusterctl.DatabaseFilename)
	database, err := os.Lstat(databasePath)
	if err != nil {
		return "", fmt.Errorf("inspect controller database: %w", err)
	}
	if !database.Mode().IsRegular() {
		return "", fmt.Errorf("controller database is not a regular file: %s", databasePath)
	}
	if database.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("controller database permissions %04o allow group or world access", database.Mode().Perm())
	}
	return absolute, nil
}

func healthHandler(response http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		response.Header().Set("Allow", "GET, HEAD")
		http.Error(response, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	response.Header().Set("Content-Type", "text/plain; charset=utf-8")
	response.Header().Set("Cache-Control", "no-store")
	response.WriteHeader(http.StatusOK)
	if request.Method == http.MethodGet {
		_, _ = response.Write([]byte("ok\n"))
	}
}

// unauthenticatedReadTimeout bounds how long a client without a certificate
// may take to send its request. The server has no read timeout because agent
// sessions and image uploads stream, so without this a slow client could hold
// enrollment and token exchange connections open indefinitely.
var unauthenticatedReadTimeout = 15 * time.Second

func unauthenticatedRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		_ = http.NewResponseController(response).SetReadDeadline(time.Now().Add(unauthenticatedReadTimeout))
		ctx, cancel := context.WithTimeout(request.Context(), 2*unauthenticatedReadTimeout)
		defer cancel()
		next.ServeHTTP(response, request.WithContext(ctx))
	})
}

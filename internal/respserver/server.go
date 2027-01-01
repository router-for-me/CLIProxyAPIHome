package respserver

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/node"
	"github.com/router-for-me/CLIProxyAPIHome/internal/respserver/dispatch"
	resppush "github.com/router-for-me/CLIProxyAPIHome/internal/respserver/push"
	"github.com/router-for-me/CLIProxyAPIHome/internal/respserver/subscribe"
	log "github.com/sirupsen/logrus"
)

type fingerprintCancellationStarter interface {
	BeginFingerprintCancellationForLifetime(context.Context, cluster.ConnectionLifetime) (int64, error)
}

type clusterHandler interface {
	ClassifyConnection(context.Context, string) (cluster.ConnectionLifetime, error)
	SubscribeMembership(context.Context, string, string, int, int64, bool, string) (cluster.ConnectionLifetime, error)
	RefreshCPALiveness(context.Context, cluster.ConnectionLifetime) error
	UpdateClientCount(context.Context, int) error
	ClusterNodes(context.Context, cluster.HomeSet) ([]byte, cluster.HomeSet, error)
	Handle(context.Context, []string, string) ([]byte, error)
	RequestClientCertificate(context.Context, string, string, []byte) ([]byte, error)
}

type Server struct {
	addr                    string
	runtime                 *home.Runtime
	registry                *dispatch.Registry
	cluster                 clusterHandler
	fingerprints            *FingerprintRegistry
	inFlightStore           dispatch.InFlightSnapshotStore
	concurrencyReleaseStore dispatch.ConcurrencyReleaseStore
	inFlightLimits          atomic.Pointer[cluster.InFlightLimits]
	clusterBroadcastMu      sync.Mutex
	clusterBroadcast        *clusterSubscriptionBroadcast
	wakeMembershipLeave     func()
}

const (
	clusterSubscriptionUpdateInterval = 30 * time.Second
	subscriptionHeartbeatInterval     = time.Second
)

const (
	respAuthSourceNone = "none"
	respAuthSourceMTLS = "mtls"

	maxRESPArrayLen                  = 1024
	maxUnauthenticatedRESPArrayLen   = 16
	maxRESPBulkLen                   = 64 << 20 // 64 MiB
	maxUnauthenticatedRESPBulkLen    = 64 << 10 // 64 KiB
	maxRESPFrameBytes                = 64 << 20 // 64 MiB
	maxUnauthenticatedRESPFrameBytes = 64 << 10 // 64 KiB
	maxRESPLineLen                   = 64 << 10 // 64 KiB
)

type respReadLimits struct {
	maxArrayLen   int
	maxBulkLen    int
	maxFrameBytes int
}

func defaultRESPReadLimits() respReadLimits {
	return respReadLimits{
		maxArrayLen:   maxRESPArrayLen,
		maxBulkLen:    maxRESPBulkLen,
		maxFrameBytes: maxRESPFrameBytes,
	}
}

func unauthenticatedRESPReadLimits() respReadLimits {
	return respReadLimits{
		maxArrayLen:   maxUnauthenticatedRESPArrayLen,
		maxBulkLen:    maxUnauthenticatedRESPBulkLen,
		maxFrameBytes: maxUnauthenticatedRESPFrameBytes,
	}
}

// New creates a new.
func New(addr string, runtime *home.Runtime) *Server {
	if errSanitize := resppush.SanitizeUsageLog(); errSanitize != nil {
		log.Errorf("usage log sanitization error: %v", errSanitize)
	}
	server := &Server{
		addr:         strings.TrimSpace(addr),
		runtime:      runtime,
		registry:     buildRegistry(),
		fingerprints: NewFingerprintRegistry(),
	}
	limits := cluster.DefaultInFlightLimits()
	server.inFlightLimits.Store(&limits)
	return server
}

// SetInFlightSnapshotStore sets the repository used to ingest in-flight observation frames.
func (s *Server) SetInFlightSnapshotStore(store dispatch.InFlightSnapshotStore) {
	if s == nil {
		return
	}
	s.inFlightStore = store
}

// SetConcurrencyReleaseStore sets the repository used to apply cumulative limiter releases.
func (s *Server) SetConcurrencyReleaseStore(store dispatch.ConcurrencyReleaseStore) {
	if s == nil {
		return
	}
	s.concurrencyReleaseStore = store
}

// ApplyInFlightConfig validates and atomically applies in-flight observation limits.
func (s *Server) ApplyInFlightConfig(cfg config.CredentialInFlightConfig) error {
	if s == nil {
		return fmt.Errorf("RESP server is nil")
	}
	limits, errLimits := cluster.InFlightLimitsFromConfig(cfg)
	if errLimits != nil {
		return errLimits
	}
	s.inFlightLimits.Store(&limits)
	return nil
}

func (s *Server) currentInFlightLimits() cluster.InFlightLimits {
	if s == nil {
		return cluster.DefaultInFlightLimits()
	}
	limits := s.inFlightLimits.Load()
	if limits == nil {
		return cluster.DefaultInFlightLimits()
	}
	return *limits
}

// FenceFingerprint drains an exact lifetime before persisting its acknowledgement.
func (s *Server) FenceFingerprint(ctx context.Context, lifetime cluster.ConnectionLifetime, revision int64, acknowledge func() error) error {
	if s == nil || s.fingerprints == nil {
		return fmt.Errorf("fingerprint registry is unavailable")
	}
	errFence := s.fingerprints.FenceAndAcknowledge(ctx, lifetime, revision, acknowledge)
	if strings.TrimSpace(lifetime.Fingerprint) != "" {
		node.GlobalRegistry().UpdateFingerprintState(lifetime.Fingerprint, "", "", 0, 0, s.fingerprints.LatestFenceRevision(lifetime))
	}
	return errFence
}

// SetClusterHandler sets a cluster handler.
func (s *Server) SetClusterHandler(handler clusterHandler) {
	if s == nil {
		return
	}
	s.cluster = handler
}

func (s *Server) syncClusterClientCount(ctx context.Context) {
	if s == nil || s.cluster == nil {
		return
	}
	if errSync := s.cluster.UpdateClientCount(ctx, node.GlobalRegistry().TotalCount()); errSync != nil {
		log.Warnf("failed to sync cluster client count: %v", errSync)
	}
}

func (s *Server) startSubscriptionUpdates(ctx context.Context, tracked *TrackedConnection, writer *safeWriter, legacyHeartbeat *subscriptionLiveness) context.CancelFunc {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	if s == nil || tracked == nil || writer == nil {
		return cancel
	}

	runLegacyHeartbeat := func() {
		heartbeatTicker := time.NewTicker(subscriptionHeartbeatInterval)
		defer heartbeatTicker.Stop()

		for {
			select {
			case <-runCtx.Done():
				return
			case <-heartbeatTicker.C:
				lifetime := tracked.Lifetime()
				if errLiveness := s.refreshSubscriptionLiveness(runCtx, lifetime, legacyHeartbeat); errLiveness != nil {
					if cluster.IsLifecycleTimeout(errLiveness) {
						// Tolerate transient waits only until the independent persistence deadline.
						// Ordinary messages and telemetry never renew that deadline.
						log.Warnf("subscription liveness refresh timed out; skipping heartbeat: %v", errLiveness)
						continue
					}
					log.Warnf("failed to refresh subscription liveness: %v", errLiveness)
					if s.fingerprints != nil {
						if errFence := s.fingerprints.Fence(context.WithoutCancel(runCtx), lifetime, s.fingerprints.LatestFenceRevision(lifetime)); errFence != nil {
							log.Warnf("failed to fence subscription after liveness failure: %v", errFence)
						}
					}
					cancel()
					return
				}
				if errSend := writer.WriteDispatchReply(subscriptionPong([]byte{})); errSend != nil {
					log.Warnf("failed to publish subscription heartbeat: %v", errSend)
					cancel()
					return
				}
			}
		}
	}
	if legacyHeartbeat != nil {
		go runLegacyHeartbeat()
	}

	if s.cluster != nil {
		updates, unsubscribe := s.subscribeClusterUpdates()
		context.AfterFunc(runCtx, unsubscribe)
		go func() {
			for {
				select {
				case <-runCtx.Done():
					return
				case update := <-updates:
					if runCtx.Err() != nil {
						return
					}
					if len(update.payload) > 0 {
						if errSend := writer.WriteDispatchReply(subscriptionMessage(clusterSubscriptionChannel, update.payload)); errSend != nil {
							log.Warnf("failed to publish cluster update to subscriber: %v", errSend)
							cancel()
							return
						}
					}
					if !update.checkRebalance {
						continue
					}
					if errSend := s.writeRebalanceInstruction(runCtx, tracked.Lifetime(), writer); errSend != nil {
						log.Debugf("failed to publish rebalance instruction: %v", errSend)
					}
				}
			}
		}()
	}

	return cancel
}

func (s *Server) refreshSubscriptionLiveness(ctx context.Context, lifetime cluster.ConnectionLifetime, liveness *subscriptionLiveness) error {
	if s == nil || s.cluster == nil {
		return fmt.Errorf("cluster lifecycle unavailable")
	}
	deadline := liveness.currentDeadline()
	if !time.Now().Before(deadline) {
		return errSubscriptionHeartbeatExpired
	}
	refreshCtx, cancelRefresh := context.WithDeadline(ctx, deadline)
	defer cancelRefresh()
	if errRefresh := s.cluster.RefreshCPALiveness(refreshCtx, lifetime); errRefresh != nil {
		return errRefresh
	}
	return liveness.persisted()
}

func buildOrWriteDispatchReply(writer *safeWriter, reply dispatch.Reply) error {
	if reply.PreWriteError != nil {
		return reply.PreWriteError
	}
	if writer == nil {
		return net.ErrClosed
	}
	return writer.WriteDispatchReply(reply)
}

func writeDispatchReplyWithFence(serverCtx context.Context, writer *safeWriter, reply dispatch.Reply, connEnv *dispatch.ConnEnv) error {
	errWrite := buildOrWriteDispatchReply(writer, reply)
	if errWrite != nil && reply.AccountedAdmission {
		fenceAccountedDispatch(serverCtx, connEnv)
	}
	return errWrite
}

func fenceAccountedDispatch(serverCtx context.Context, connEnv *dispatch.ConnEnv) {
	if connEnv == nil {
		return
	}
	if connEnv.FenceFingerprint != nil {
		fenceCtx, cancelFence := context.WithTimeout(context.WithoutCancel(serverCtx), 5*time.Second)
		if errFence := connEnv.FenceFingerprint(fenceCtx, "accounted_dispatch_delivery_failed"); errFence != nil {
			log.Errorf("failed to fence ambiguous concurrency admission: %v", errFence)
		}
		cancelFence()
	}
	if connEnv.CloseLocalFingerprint != nil {
		connEnv.CloseLocalFingerprint()
	}
}

func (s *Server) writeNoAuth(writer *safeWriter) {
	if writer == nil {
		return
	}
	_ = writer.WriteRedisError("NOAUTH Authentication required.")
}

func isRESPAuthenticated(source string) bool {
	source = strings.TrimSpace(source)
	return source == respAuthSourceMTLS
}

func isMTLSAuthenticated(conn net.Conn) bool {
	stater, ok := conn.(interface{ ConnectionState() tls.ConnectionState })
	if !ok {
		return false
	}
	state := stater.ConnectionState()
	return len(state.PeerCertificates) > 0 && len(state.VerifiedChains) > 0
}

func peerCertificateNodeID(conn net.Conn) string {
	stater, ok := conn.(interface{ ConnectionState() tls.ConnectionState })
	if !ok {
		return ""
	}
	state := stater.ConnectionState()
	if len(state.PeerCertificates) == 0 || state.PeerCertificates[0] == nil {
		return ""
	}
	return strings.TrimSpace(state.PeerCertificates[0].Subject.CommonName)
}

func peerCertificateFingerprint(conn net.Conn) string {
	stater, ok := conn.(interface{ ConnectionState() tls.ConnectionState })
	if !ok {
		return ""
	}
	state := stater.ConnectionState()
	if len(state.PeerCertificates) == 0 || state.PeerCertificates[0] == nil || len(state.PeerCertificates[0].Raw) == 0 {
		return ""
	}
	sum := sha256.Sum256(state.PeerCertificates[0].Raw)
	return hex.EncodeToString(sum[:])
}

func subscriptionMessage(channel string, payload []byte) dispatch.Reply {
	return dispatch.Array(
		dispatch.BulkString([]byte("message")),
		dispatch.BulkString([]byte(channel)),
		dispatch.BulkString(payload),
	)
}

func subscriptionPong(payload []byte) dispatch.Reply {
	if payload == nil {
		payload = []byte{}
	}
	return dispatch.Array(
		dispatch.BulkString([]byte("pong")),
		dispatch.BulkString(payload),
	)
}

// HandleConn handles handle conn.
func (s *Server) HandleConn(ctx context.Context, conn net.Conn) {
	// Validate request inputs before mutating persisted state.
	if s == nil || conn == nil {
		return
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Errorf("panic while handling resp connection from %v: %v", conn.RemoteAddr(), recovered)
			if errClose := conn.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
				log.Errorf("resp connection close error after panic: %v", errClose)
			}
		}
	}()
	if ctx == nil {
		ctx = context.Background()
	}

	clientIP, _ := resolveRemoteIP(conn.RemoteAddr())
	if s.runtime != nil {
		if cfg := s.runtime.Config(); cfg != nil && !isClientHostAllowed(clientIP, cfg.AllowHost) {
			log.Warnf("resp connection rejected from disallowed host %s", clientIP)
			if errClose := conn.Close(); errClose != nil {
				log.Errorf("resp disallowed connection close error: %v", errClose)
			}
			return
		}
	}
	authSource := respAuthSourceNone
	clientNodeID := ""
	clientCertificateFingerprint := ""
	if isMTLSAuthenticated(conn) {
		authSource = respAuthSourceMTLS
		clientNodeID = peerCertificateNodeID(conn)
		clientCertificateFingerprint = peerCertificateFingerprint(conn)
	}
	reader := bufio.NewReader(conn)
	writer := newSafeWriter(conn)
	connectionLifetime := cluster.ConnectionLifetime{
		Fingerprint: clientCertificateFingerprint,
	}
	if s.cluster != nil && clientCertificateFingerprint != "" {
		classifiedLifetime, errClassify := s.cluster.ClassifyConnection(ctx, clientCertificateFingerprint)
		if errClassify != nil {
			log.Warnf("failed to classify RESP connection membership: %v", errClassify)
			if errClose := conn.Close(); errClose != nil {
				log.Errorf("resp membership classification connection close error: %v", errClose)
			}
			return
		}
		connectionLifetime = classifiedLifetime
	}
	tracked, errAccept := s.fingerprints.Accept(ctx, conn, connectionLifetime)
	if errAccept != nil {
		log.Warnf("failed to track RESP connection: %v", errAccept)
		if errClose := conn.Close(); errClose != nil {
			log.Errorf("resp tracking rejection connection close error: %v", errClose)
		}
		return
	}
	connectionCtx := tracked.Context()
	if clientCertificateFingerprint != "" {
		node.GlobalRegistry().UpdateFingerprintState(clientCertificateFingerprint, clientNodeID, clientIP, 1, 0, s.fingerprints.LatestFenceRevision(connectionLifetime))
	}
	connectedAt := time.Now()
	addedNode := false
	var unsubscribeConfig func()
	var cancelSubscriptionUpdates context.CancelFunc
	var liveness *subscriptionLiveness
	var pendingConfigSubscriptionReady chan struct{}
	var pendingConfigSubscriptionAborted chan struct{}
	defer func() {
		if pendingConfigSubscriptionAborted != nil {
			close(pendingConfigSubscriptionAborted)
			pendingConfigSubscriptionAborted = nil
		}
		if pendingConfigSubscriptionReady != nil {
			close(pendingConfigSubscriptionReady)
			pendingConfigSubscriptionReady = nil
		}
		if cancelSubscriptionUpdates != nil {
			cancelSubscriptionUpdates()
			cancelSubscriptionUpdates = nil
		}
		if unsubscribeConfig != nil {
			unsubscribeConfig()
			unsubscribeConfig = nil
		}
		if addedNode {
			if clientCertificateFingerprint != "" {
				node.GlobalRegistry().UpdateFingerprintSubscription(clientCertificateFingerprint, clientNodeID, clientIP, -1)
			} else {
				node.GlobalRegistry().RemoveWithNodeID(clientIP, clientNodeID)
			}
			s.syncClusterClientCount(ctx)
			addedNode = false
		}
		if clientCertificateFingerprint != "" {
			node.GlobalRegistry().UpdateFingerprintState(clientCertificateFingerprint, clientNodeID, clientIP, -1, 0, s.fingerprints.LatestFenceRevision(tracked.Lifetime()))
		}
		if errClose := tracked.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
			log.Errorf("resp connection close error: %v", errClose)
		}
	}()

	connEnv := &dispatch.ConnEnv{
		AttachSubscriptionLifetimeFunc: tracked.AttachSubscriptionLifetime,
		FenceFingerprint: func(fenceCtx context.Context, _ string) error {
			starter, ok := s.cluster.(fingerprintCancellationStarter)
			if !ok || starter == nil {
				return fmt.Errorf("cluster fingerprint cancellation is unavailable")
			}
			_, errBegin := starter.BeginFingerprintCancellationForLifetime(fenceCtx, connectionLifetime)
			return errBegin
		},
		CloseLocalFingerprint: func() {
			if s.fingerprints == nil {
				return
			}
			if errFence := s.fingerprints.Fence(context.WithoutCancel(ctx), connectionLifetime, s.fingerprints.LatestFenceRevision(connectionLifetime)); errFence != nil {
				log.Errorf("failed to locally fence ambiguous concurrency admission: %v", errFence)
			}
		},
		SubscribeConfigYAML: func() (int64, error) {
			if s.runtime == nil {
				return 0, fmt.Errorf("runtime not ready")
			}
			if unsubscribeConfig != nil {
				return 1, nil
			}
			if liveness == nil {
				var errWatch error
				liveness, errWatch = s.fingerprints.watchSubscriptionLiveness(tracked.Lifetime())
				if errWatch != nil {
					return 0, errWatch
				}
			}
			if !addedNode {
				if clientCertificateFingerprint != "" {
					node.GlobalRegistry().UpdateFingerprintSubscription(clientCertificateFingerprint, clientNodeID, clientIP, 1)
				} else {
					node.GlobalRegistry().AddWithNodeID(clientIP, clientNodeID, connectedAt)
				}
				s.syncClusterClientCount(ctx)
				addedNode = true
			}
			ready := make(chan struct{})
			aborted := make(chan struct{})
			pendingConfigSubscriptionReady = ready
			pendingConfigSubscriptionAborted = aborted
			delivery := newConfigSubscriptionDelivery(connectionCtx, writer, ready, aborted)
			unsubscribeConfig = s.runtime.SubscribeConfigYAML(delivery.Write)
			return 1, nil
		},
		UnsubscribeConfigYAML: func() (int64, error) {
			if unsubscribeConfig == nil {
				return 0, nil
			}
			if cancelSubscriptionUpdates != nil {
				cancelSubscriptionUpdates()
				cancelSubscriptionUpdates = nil
			}
			unsubscribeConfig()
			unsubscribeConfig = nil
			if addedNode {
				if clientCertificateFingerprint != "" {
					node.GlobalRegistry().UpdateFingerprintSubscription(clientCertificateFingerprint, clientNodeID, clientIP, -1)
				} else {
					node.GlobalRegistry().RemoveWithNodeID(clientIP, clientNodeID)
				}
				s.syncClusterClientCount(ctx)
				addedNode = false
			}
			return 0, nil
		},
		IsSubscribed: func() bool {
			return unsubscribeConfig != nil
		},
	}
	if s.cluster != nil && clientCertificateFingerprint != "" {
		connEnv.SubscribeMembership = func(subscriptionCtx context.Context, protocolVersion int, lifecycleConfigRevision int64, takeover bool, instanceID string) (cluster.ConnectionLifetime, error) {
			lifetime, errSubscribe := s.cluster.SubscribeMembership(subscriptionCtx, clientCertificateFingerprint, clientNodeID, protocolVersion, lifecycleConfigRevision, takeover, instanceID)
			if errSubscribe != nil {
				return cluster.ConnectionLifetime{}, errSubscribe
			}
			var errWatch error
			liveness, errWatch = s.fingerprints.watchSubscriptionLiveness(lifetime)
			if errWatch != nil {
				return cluster.ConnectionLifetime{}, errWatch
			}
			return lifetime, nil
		}
	}

	readLimits := unauthenticatedRESPReadLimits()
	if isRESPAuthenticated(authSource) {
		readLimits = defaultRESPReadLimits()
	}

	for {
		pendingConfigSubscriptionReady = nil
		pendingConfigSubscriptionAborted = nil
		args, errRead := readRESPArrayWithLimits(reader, readLimits)
		if errRead != nil {
			if !errors.Is(errRead, io.EOF) {
				_ = writer.WriteRedisError("ERR " + errRead.Error())
			}
			return
		}

		finishHandler, errBeginHandler := tracked.BeginHandler()
		if errBeginHandler != nil {
			log.Warnf("failed to begin RESP handler: %v", errBeginHandler)
			return
		}
		if clientCertificateFingerprint != "" {
			node.GlobalRegistry().UpdateFingerprintState(clientCertificateFingerprint, clientNodeID, clientIP, 0, 1, s.fingerprints.LatestFenceRevision(tracked.Lifetime()))
		}

		var reply dispatch.Reply
		hasReply := false
		closeConnection := false
		var livenessFailure *cluster.ConnectionLifetime
		func() {
			defer func() {
				finishHandler()
				if clientCertificateFingerprint != "" {
					node.GlobalRegistry().UpdateFingerprintState(clientCertificateFingerprint, clientNodeID, clientIP, 0, -1, s.fingerprints.LatestFenceRevision(tracked.Lifetime()))
				}
			}()
			if len(args) == 0 {
				_ = writer.WriteRedisError("ERR empty command")
				return
			}
			cmd := strings.ToUpper(strings.TrimSpace(args[0]))
			if cmd == "CERTIFICATE" {
				if authSource != respAuthSourceNone {
					_ = writer.WriteRedisError("ERR certificate request is only allowed before authentication")
					return
				}
				if s.cluster == nil {
					_ = writer.WriteRedisError("ERR cluster disabled")
					return
				}
				if len(args) != 5 || !strings.EqualFold(strings.TrimSpace(args[1]), "REQUEST") {
					_ = writer.WriteRedisError("ERR wrong number of arguments for 'certificate request' command")
					return
				}
				payload, errCertificate := s.cluster.RequestClientCertificate(connectionCtx, args[2], args[3], []byte(args[4]))
				if errCertificate != nil {
					_ = writer.WriteRedisError("ERR " + errCertificate.Error())
					return
				}
				_ = writer.WriteRedisBulkString(payload)
				return
			}
			if cmd == clusterCommand {
				if !isRESPAuthenticated(authSource) {
					s.writeNoAuth(writer)
					return
				}
				if s.cluster == nil {
					_ = writer.WriteRedisError("ERR cluster disabled")
					return
				}
				if len(args) >= 2 && strings.EqualFold(args[1], "LEAVE") {
					s.handleMembershipLeave(connectionCtx, tracked, writer, args)
					return
				}
				if len(args) >= 2 && strings.EqualFold(args[1], "BALANCE") {
					handler, supported := s.cluster.(clusterRebalanceHandler)
					if !supported {
						_ = writer.WriteRedisError("ERR cluster rebalance unsupported")
						return
					}
					payload, errRebalance := handler.HandleRebalance(connectionCtx, tracked.Lifetime(), args)
					if errRebalance != nil {
						_ = writer.WriteRedisError(cluster.FormatRESPError(errRebalance))
						return
					}
					_ = writer.WriteRedisBulkString(payload)
					return
				}
				payload, errCluster := s.cluster.Handle(connectionCtx, args, clientIP)
				if errCluster != nil {
					_ = writer.WriteRedisError(cluster.FormatRESPError(errCluster))
					return
				}
				_ = writer.WriteRedisBulkString(payload)
				return
			}
			if cmd != "AUTH" && !isRESPAuthenticated(authSource) {
				s.writeNoAuth(writer)
				return
			}
			if cmd == "PING" {
				// Only an explicit client heartbeat can renew a negotiated subscription.
				// Telemetry and malformed PINGs never touch the membership.
				heartbeat := len(args) == 2 && args[1] == subscribe.ClientHeartbeatV1
				if !connEnv.ClientHeartbeat {
					heartbeat = len(args) == 1 || (len(args) == 2 && !strings.HasPrefix(args[1], "home-rtt/"))
				}
				if unsubscribeConfig != nil && heartbeat {
					lifetime := tracked.Lifetime()
					if errLiveness := s.refreshSubscriptionLiveness(connectionCtx, lifetime, liveness); errLiveness != nil {
						if cluster.IsLifecycleTimeout(errLiveness) {
							// The independent watchdog still fences at the last persisted heartbeat's deadline.
							log.Warnf("subscription liveness refresh timed out; skipping PING reply: %v", errLiveness)
							return
						}
						log.Warnf("failed to refresh subscription liveness: %v", errLiveness)
						livenessFailure = &lifetime
						closeConnection = true
						return
					}
				}
				switch len(args) {
				case 1:
					if unsubscribeConfig != nil {
						_ = writer.WriteDispatchReply(subscriptionPong([]byte{}))
					} else {
						_ = writer.WriteRedisSimpleString("PONG")
					}
				case 2:
					if unsubscribeConfig != nil {
						_ = writer.WriteDispatchReply(subscriptionPong([]byte(args[1])))
					} else {
						_ = writer.WriteRedisBulkString([]byte(args[1]))
					}
				default:
					_ = writer.WriteRedisError("ERR wrong number of arguments for 'ping' command")
				}
				return
			}
			if cmd == "AUTH" {
				_ = writer.WriteRedisError("ERR RESP AUTH disabled; use mTLS")
				return
			}
			reply = dispatch.Err("registry not ready")
			if s.registry != nil {
				reply = s.registry.Execute(connectionCtx, dispatch.Env{
					Runtime:                      s.runtime,
					ClientIP:                     clientIP,
					NodeID:                       clientNodeID,
					ClientCertificateFingerprint: clientCertificateFingerprint,
					ConnectionLifetime:           connectionLifetime,
					Conn:                         connEnv,
					InFlightStore:                s.inFlightStore,
					InFlightLimits:               s.currentInFlightLimits(),
					ConcurrencyReleaseStore:      s.concurrencyReleaseStore,
				}, args)
			}
			hasReply = true
		}()
		if livenessFailure != nil {
			if errFence := s.fingerprints.Fence(context.WithoutCancel(connectionCtx), *livenessFailure, s.fingerprints.LatestFenceRevision(*livenessFailure)); errFence != nil {
				log.Warnf("failed to fence subscription after client PING liveness failure: %v", errFence)
			}
		}
		if closeConnection {
			return
		}
		if !hasReply {
			continue
		}
		if reply.SubscriptionLifetime != nil {
			if errAttach := connEnv.AttachSubscriptionLifetime(*reply.SubscriptionLifetime); errAttach != nil {
				if pendingConfigSubscriptionReady != nil {
					close(pendingConfigSubscriptionAborted)
					pendingConfigSubscriptionAborted = nil
					close(pendingConfigSubscriptionReady)
					pendingConfigSubscriptionReady = nil
				}
				log.Warnf("failed to attach RESP subscription lifetime: %v", errAttach)
				return
			}
		}
		if errWrite := writeDispatchReplyWithFence(ctx, writer, reply, connEnv); errWrite != nil {
			if pendingConfigSubscriptionReady != nil {
				close(pendingConfigSubscriptionAborted)
				pendingConfigSubscriptionAborted = nil
				close(pendingConfigSubscriptionReady)
				pendingConfigSubscriptionReady = nil
			}
			log.Errorf("resp write reply error: %v", errWrite)
			return
		}
		if pendingConfigSubscriptionReady != nil {
			if connEnv.MembershipLeave {
				if errReceipt := tracked.writeLeaveReceipt(writer); errReceipt != nil {
					log.Warn("failed to send Home membership leave receipt")
					return
				}
			}
			payload, errConfig := s.runtime.ReadConfigYAMLContext(connectionCtx)
			if errConfig != nil {
				close(pendingConfigSubscriptionAborted)
				pendingConfigSubscriptionAborted = nil
				close(pendingConfigSubscriptionReady)
				pendingConfigSubscriptionReady = nil
				log.Warnf("failed to publish initial config snapshot: %v", errConfig)
				return
			}
			if errInitial := writer.WriteDispatchReply(subscriptionMessage(configSubscriptionChannel, payload)); errInitial != nil {
				close(pendingConfigSubscriptionAborted)
				pendingConfigSubscriptionAborted = nil
				close(pendingConfigSubscriptionReady)
				pendingConfigSubscriptionReady = nil
				log.Warnf("failed to publish initial config snapshot: %v", errInitial)
				return
			}
			close(pendingConfigSubscriptionReady)
			pendingConfigSubscriptionReady = nil
			pendingConfigSubscriptionAborted = nil
			legacyHeartbeat := liveness
			if connEnv.ClientHeartbeat {
				// The exact lifetime's watchdog stays armed even without a server ticker.
				legacyHeartbeat = nil
			}
			cancelSubscriptionUpdates = s.startSubscriptionUpdates(connectionCtx, tracked, writer, legacyHeartbeat)
		}
	}
}

// readRESPArray reads a resp array.
func readRESPArray(reader *bufio.Reader) ([]string, error) {
	return readRESPArrayWithLimits(reader, defaultRESPReadLimits())
}

func readRESPArrayWithLimit(reader *bufio.Reader, maxBulkLen int) ([]string, error) {
	limits := defaultRESPReadLimits()
	if maxBulkLen > 0 && maxBulkLen < limits.maxBulkLen {
		limits.maxBulkLen = maxBulkLen
		limits.maxFrameBytes = maxBulkLen
	}
	return readRESPArrayWithLimits(reader, limits)
}

func readRESPArrayWithLimits(reader *bufio.Reader, limits respReadLimits) ([]string, error) {
	if limits.maxArrayLen <= 0 || limits.maxArrayLen > maxRESPArrayLen {
		limits.maxArrayLen = maxRESPArrayLen
	}
	if limits.maxBulkLen <= 0 || limits.maxBulkLen > maxRESPBulkLen {
		limits.maxBulkLen = maxRESPBulkLen
	}
	if limits.maxFrameBytes <= 0 || limits.maxFrameBytes > maxRESPFrameBytes {
		limits.maxFrameBytes = maxRESPFrameBytes
	}

	// Decode the wire frame before dispatching command handling.
	prefix, errRead := reader.ReadByte()
	if errRead != nil {
		return nil, errRead
	}
	if prefix != '*' {
		return nil, fmt.Errorf("protocol error")
	}
	line, errLine := readRESPLine(reader)
	if errLine != nil {
		return nil, errLine
	}
	count, errAtoi := strconv.Atoi(line)
	if errAtoi != nil || count < 0 || count > limits.maxArrayLen {
		return nil, fmt.Errorf("protocol error")
	}
	args := make([]string, 0, count)
	remainingBytes := limits.maxFrameBytes
	for i := 0; i < count; i++ {
		value, errValue := readRESPStringWithBudget(reader, limits.maxBulkLen, &remainingBytes)
		if errValue != nil {
			return nil, errValue
		}
		args = append(args, value)
	}
	return args, nil
}

// readRESPString reads a resp string.
func readRESPString(reader *bufio.Reader) (string, error) {
	return readRESPStringWithBudget(reader, maxRESPBulkLen, nil)
}

func readRESPStringWithLimit(reader *bufio.Reader, maxBulkLen int) (string, error) {
	return readRESPStringWithBudget(reader, maxBulkLen, nil)
}

func readRESPStringWithBudget(reader *bufio.Reader, maxBulkLen int, remainingBytes *int) (string, error) {
	prefix, errRead := reader.ReadByte()
	if errRead != nil {
		return "", errRead
	}
	switch prefix {
	case '$':
		return readRESPBulkStringWithBudget(reader, maxBulkLen, remainingBytes)
	case '+', ':':
		line, errLine := readRESPLine(reader)
		if errLine != nil {
			return "", errLine
		}
		if remainingBytes != nil {
			if len(line) > *remainingBytes {
				return "", fmt.Errorf("protocol error")
			}
			*remainingBytes -= len(line)
		}
		return line, nil
	default:
		return "", fmt.Errorf("protocol error")
	}
}

// readRESPBulkString reads a resp bulk string.
func readRESPBulkString(reader *bufio.Reader) (string, error) {
	return readRESPBulkStringWithBudget(reader, maxRESPBulkLen, nil)
}

func readRESPBulkStringWithLimit(reader *bufio.Reader, maxBulkLen int) (string, error) {
	return readRESPBulkStringWithBudget(reader, maxBulkLen, nil)
}

func readRESPBulkStringWithBudget(reader *bufio.Reader, maxBulkLen int, remainingBytes *int) (string, error) {
	if maxBulkLen <= 0 || maxBulkLen > maxRESPBulkLen {
		maxBulkLen = maxRESPBulkLen
	}
	line, errLine := readRESPLine(reader)
	if errLine != nil {
		return "", errLine
	}
	length, errAtoi := strconv.Atoi(line)
	if errAtoi != nil {
		return "", fmt.Errorf("protocol error")
	}
	if length < -1 {
		return "", fmt.Errorf("protocol error")
	}
	if length < 0 {
		return "", nil
	}
	if length > maxBulkLen || (remainingBytes != nil && length > *remainingBytes) {
		return "", fmt.Errorf("bulk string too large")
	}
	buf := make([]byte, length+2)
	if _, errRead := io.ReadFull(reader, buf); errRead != nil {
		return "", errRead
	}
	if buf[length] != '\r' || buf[length+1] != '\n' {
		return "", fmt.Errorf("protocol error")
	}
	if remainingBytes != nil {
		*remainingBytes -= length
	}
	return string(buf[:length]), nil
}

// readRESPLine reads a resp line.
func readRESPLine(reader *bufio.Reader) (string, error) {
	var buf []byte
	for {
		fragment, errRead := reader.ReadSlice('\n')
		if len(buf)+len(fragment) > maxRESPLineLen+2 {
			return "", fmt.Errorf("protocol error")
		}
		if errRead == nil {
			var line string
			if len(buf) == 0 {
				line = string(fragment)
			} else {
				buf = append(buf, fragment...)
				line = string(buf)
			}
			line = strings.TrimSuffix(line, "\n")
			line = strings.TrimSuffix(line, "\r")
			if len(line) > maxRESPLineLen {
				return "", fmt.Errorf("protocol error")
			}
			return line, nil
		}
		if errors.Is(errRead, bufio.ErrBufferFull) {
			buf = append(buf, fragment...)
			continue
		}
		return "", errRead
	}
}

// writeRedisSimpleString writes a redis simple string.
func writeRedisSimpleString(writer respWriter, value string) error {
	if writer == nil {
		return net.ErrClosed
	}
	_, errWrite := writer.WriteString("+" + value + "\r\n")
	return errWrite
}

// writeRedisError writes a redis error.
func writeRedisError(writer respWriter, message string) error {
	if writer == nil {
		return net.ErrClosed
	}
	_, errWrite := writer.WriteString("-" + message + "\r\n")
	return errWrite
}

// writeRedisNilBulkString writes a redis nil bulk string.
func writeRedisNilBulkString(writer respWriter) error {
	if writer == nil {
		return net.ErrClosed
	}
	_, errWrite := writer.WriteString("$-1\r\n")
	return errWrite
}

// writeRedisBulkString writes a redis bulk string.
func writeRedisBulkString(writer respWriter, payload []byte) error {
	if writer == nil {
		return net.ErrClosed
	}
	if payload == nil {
		return writeRedisNilBulkString(writer)
	}
	if _, errWrite := writer.WriteString("$" + strconv.Itoa(len(payload)) + "\r\n"); errWrite != nil {
		return errWrite
	}
	if _, errWrite := writer.Write(payload); errWrite != nil {
		return errWrite
	}
	_, errWrite := writer.WriteString("\r\n")
	return errWrite
}

// writeRedisInteger writes a redis integer.
func writeRedisInteger(writer respWriter, value int64) error {
	if writer == nil {
		return net.ErrClosed
	}
	_, errWrite := writer.WriteString(":" + strconv.FormatInt(value, 10) + "\r\n")
	return errWrite
}

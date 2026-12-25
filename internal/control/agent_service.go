package control

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"connectrpc.com/connect"
	orchv1alpha1 "github.com/TorstenDittmann/orch/gen/orch/v1alpha1"
	"github.com/TorstenDittmann/orch/gen/orch/v1alpha1/orchv1alpha1connect"
	"github.com/TorstenDittmann/orch/internal/config"
	"github.com/TorstenDittmann/orch/internal/model"
	"github.com/TorstenDittmann/orch/internal/security"
	"github.com/TorstenDittmann/orch/internal/store"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	firstAgentMessageTimeout = 10 * time.Second
	maxReportedAllocations   = 1000
	maxReportedRoutes        = 1000
	maxReportedCronJobs      = 132
	maxReportedJobRuns       = 2640
)

type agentService struct {
	orchv1alpha1connect.UnimplementedAgentServiceHandler
	state      *store.Store
	sessions   *sessionManager
	reconciler *Reconciler
	now        func() time.Time
	caPEM      []byte
	caKey      []byte
	random     io.Reader
	upgrades   *agentUpgrades
	autoscaler *autoscaler
}

type receivedAgentMessage struct {
	message *orchv1alpha1.ConnectRequest
	err     error
}

func (s *agentService) Connect(ctx context.Context, stream *connect.BidiStream[orchv1alpha1.ConnectRequest, orchv1alpha1.ConnectResponse]) error {
	credential, err := requireAgentCredential(ctx)
	if err != nil {
		return err
	}
	nodeID := credential.nodeID
	received := make(chan receivedAgentMessage, 1)
	receiveContext, cancelReceive := context.WithCancel(ctx)
	defer cancelReceive()
	go receiveAgentMessages(receiveContext, stream, received)
	firstTimer := time.NewTimer(firstAgentMessageTimeout)
	defer firstTimer.Stop()
	var first *orchv1alpha1.ConnectRequest
	select {
	case <-ctx.Done():
		return connect.NewError(connect.CodeCanceled, ctx.Err())
	case <-firstTimer.C:
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New("agent Hello was not received in time"))
	case item := <-received:
		if item.err != nil {
			return streamReceiveError(item.err)
		}
		first = item.message
	}
	if err := rejectUnknownMessage(first); err != nil {
		return err
	}
	hello := first.GetHello()
	if hello == nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("Hello must be the first agent message"))
	}
	if err := validateHello(hello, nodeID); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	if credential.slot == "PENDING" {
		if _, err := s.state.PromoteAgentCertificate(ctx, nodeID, credential.serial, s.now().UTC()); err != nil {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("activate pending agent certificate"))
		}
	}

	sessionContext, cancel := context.WithCancel(ctx)
	defer cancel()
	session, err := s.sessions.register(sessionContext, nodeID, hello.GetBootId(), cancel)
	if err != nil {
		return connect.NewError(connect.CodeAlreadyExists, err)
	}
	defer s.sessions.unregister(session)
	session.mu.Lock()
	session.version, session.buildID = hello.GetAgentVersion(), hello.GetAgentBuildId()
	session.architecture, session.selfUpgrade = hello.GetArchitecture(), hello.GetSelfUpgrade()
	session.offsiteBackups = hello.GetOffsiteBackups()
	session.encryptedBackups = hello.GetEncryptedBackups()
	session.volumeMoves = hello.GetVolumeMoves()
	session.osUpdates, session.controllerHost = hello.GetOsUpdates(), hello.GetControllerHost()
	session.mu.Unlock()
	s.upgrades.kick()
	if err := s.state.UpdateAgentCapabilities(ctx, model.AgentCapabilities{
		NodeID: nodeID, BootID: hello.GetBootId(), OperatingSystem: hello.GetOperatingSystem(),
		Architecture: hello.GetArchitecture(), RuntimeVersion: hello.GetRuntimeVersion(),
		Snapshotter: hello.GetSnapshotter(), CgroupsV2: hello.GetCgroupsV2(),
		CNIVersion: hello.GetCniVersion(), Nftables: hello.GetNftables(),
		CNIPluginsVersion: hello.GetCniPluginsVersion(), DNSAvailable: hello.GetDnsAvailable(),
		CaddyVersion: hello.GetCaddyVersion(), TotalCPUMillis: hello.GetTotalCpuMillis(),
		TotalMemoryBytes: hello.GetTotalMemoryBytes(), AllocatableCPUMillis: hello.GetAllocatableCpuMillis(),
		AllocatableMemoryBytes: hello.GetAllocatableMemoryBytes(), AdvertiseAddress: hello.GetAdvertiseAddress(),
		WireGuardPublicKey: hello.GetWireguardPublicKey(), WireGuardListenPort: hello.GetWireguardListenPort(),
		SeenAt: s.now().UTC(),
	}); err != nil {
		return connect.NewError(connect.CodeInternal, errors.New("record agent capabilities"))
	}
	s.restoreAfterOSUpdate(ctx, nodeID, hello.GetBootId())
	// A failed reconcile must not end the session: the agent still receives
	// its current assignment and the periodic reconcile retries.
	if err := s.reconciler.Reconcile(ctx); err != nil {
		slog.Warn("reconcile after agent hello failed", "node", nodeID, "error", err)
	}
	assignment, err := s.state.CurrentAssignment(ctx, nodeID)
	if err == nil {
		assignment, err = s.reconciler.HydrateAssignment(ctx, assignment)
		if err != nil {
			return connect.NewError(connect.CodeInternal, errors.New("hydrate current agent assignment"))
		}
		enqueueErr := enqueueAssignment(session, assignment)
		wipeMaterials(assignment.Materials)
		if enqueueErr != nil {
			return connect.NewError(connect.CodeResourceExhausted, enqueueErr)
		}
	} else if !errors.Is(err, store.ErrAssignmentNotFound) {
		return connect.NewError(connect.CodeInternal, errors.New("read current agent assignment"))
	}

	heartbeat := time.NewTimer(agentHeartbeatTimeout)
	defer heartbeat.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-sessionContext.Done():
			return nil
		case response := <-session.send:
			if err := stream.Send(response); err != nil {
				return streamReceiveError(err)
			}
		case <-heartbeat.C:
			return connect.NewError(connect.CodeDeadlineExceeded, errors.New("agent heartbeat timed out"))
		case item := <-received:
			if item.err != nil {
				if errors.Is(item.err, io.EOF) || errors.Is(item.err, context.Canceled) {
					return nil
				}
				return streamReceiveError(item.err)
			}
			if err := rejectUnknownMessage(item.message); err != nil {
				return err
			}
			if item.message.GetHello() != nil {
				return connect.NewError(connect.CodeInvalidArgument, errors.New("Hello may be sent only once"))
			}
			if err := s.handleAgentMessage(ctx, session, item.message); err != nil {
				slog.Warn("agent message rejected", "node", nodeID, "message_type", fmt.Sprintf("%T", item.message.GetMessage()), "error", err)
				return err
			}
			s.sessions.touch(session)
			if !heartbeat.Stop() {
				select {
				case <-heartbeat.C:
				default:
				}
			}
			heartbeat.Reset(agentHeartbeatTimeout)
		}
	}
}

func (s *agentService) RenewCertificate(ctx context.Context, request *connect.Request[orchv1alpha1.RenewCertificateRequest]) (*connect.Response[orchv1alpha1.RenewCertificateResponse], error) {
	credential, err := requireAgentCredential(ctx)
	if err != nil {
		return nil, err
	}
	if credential.slot != "CURRENT" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("pending agent certificate must activate before another renewal"))
	}
	if err := rejectUnknownMessage(request.Msg); err != nil {
		return nil, err
	}
	csrDER := request.Msg.GetCertificateRequestDer()
	if len(csrDER) == 0 || len(csrDER) > 16<<10 || !idempotencyKeyPattern.MatchString(request.Msg.GetIdempotencyKey()) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("certificate request or idempotency key is invalid"))
	}
	node, err := s.state.NodeByID(ctx, credential.nodeID)
	if err != nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("agent node is unavailable"))
	}
	publicKeyHash, err := security.AgentCSRPublicKeyHash(csrDER)
	if err != nil || publicKeyHash != node.PublicKeyHash {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("renewal CSR does not use the enrolled agent key"))
	}
	now := s.now().UTC()
	randomSource := s.random
	if randomSource == nil {
		randomSource = rand.Reader
	}
	signed, err := security.SignAgentCertificate(s.caPEM, s.caKey, node.ClusterID, node.ID, csrDER, now, randomSource)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("sign renewed agent certificate"))
	}
	digest := sha256.Sum256(csrDER)
	result, err := s.state.IssueAgentCertificateRenewal(ctx, model.RenewAgentCertificate{
		NodeID: node.ID, CurrentSerial: credential.serial, PublicKeyHash: publicKeyHash,
		CertificateSerial: signed.Serial, CertificatePEM: signed.CertificatePEM, CertificateNotAfter: signed.NotAfter,
		IdempotencyKey: request.Msg.GetIdempotencyKey(), RequestHash: hex.EncodeToString(digest[:]), CreatedAt: now,
	})
	if errors.Is(err, store.ErrIdempotencyConflict) || errors.Is(err, store.ErrCertificateRenewalPending) {
		return nil, connect.NewError(connect.CodeAlreadyExists, err)
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewResponse(&orchv1alpha1.RenewCertificateResponse{NodeId: result.NodeID,
		AgentCertificatePem: append([]byte(nil), result.CertificatePEM...), ExpiresAt: timestamppb.New(result.ExpiresAt),
		Changed: result.Changed, EventSequence: result.EventSequence}), nil
}

func receiveAgentMessages(ctx context.Context, stream *connect.BidiStream[orchv1alpha1.ConnectRequest, orchv1alpha1.ConnectResponse], output chan<- receivedAgentMessage) {
	for {
		message, err := stream.Receive()
		select {
		case <-ctx.Done():
			return
		case output <- receivedAgentMessage{message: message, err: err}:
		}
		if err != nil {
			return
		}
	}
}

func (s *agentService) handleAgentMessage(ctx context.Context, session *agentSession, request *orchv1alpha1.ConnectRequest) error {
	switch message := request.GetMessage().(type) {
	case *orchv1alpha1.ConnectRequest_AssignmentAck:
		if message.AssignmentAck == nil || len(message.AssignmentAck.ProtoReflect().GetUnknown()) != 0 || message.AssignmentAck.GetBootId() != session.bootID {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("assignment ACK has the wrong boot id"))
		}
		if err := s.state.AcknowledgeAssignment(ctx, session.nodeID, message.AssignmentAck.GetGeneration(), message.AssignmentAck.GetDigest()); err != nil {
			if errors.Is(err, store.ErrAssignmentNotFound) {
				return connect.NewError(connect.CodeFailedPrecondition, err)
			}
			return connect.NewError(connect.CodeInvalidArgument, err)
		}
	case *orchv1alpha1.ConnectRequest_AllocationReport:
		if message.AllocationReport == nil || len(message.AllocationReport.ProtoReflect().GetUnknown()) != 0 || message.AllocationReport.GetBootId() != session.bootID {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("allocation report has the wrong boot id"))
		}
		if len(message.AllocationReport.GetAllocations()) > maxReportedAllocations ||
			len(message.AllocationReport.GetRoutes()) > maxReportedRoutes ||
			len(message.AllocationReport.GetTcpRoutes()) > maxReportedRoutes ||
			len(message.AllocationReport.GetCronJobs()) > maxReportedCronJobs ||
			len(message.AllocationReport.GetJobRuns()) > maxReportedJobRuns {
			return connect.NewError(connect.CodeResourceExhausted, errors.New("allocation report is too large"))
		}
		report, err := allocationReportModel(session.nodeID, message.AllocationReport, s.now().UTC())
		if err != nil {
			return connect.NewError(connect.CodeInvalidArgument, err)
		}
		recorded, err := s.state.RecordAgentReport(ctx, report)
		if err != nil {
			if errors.Is(err, store.ErrStaleAgentReport) {
				return connect.NewError(connect.CodeFailedPrecondition, err)
			}
			// A well-formed report that does not fit the acknowledged
			// assignment is dropped, not fatal. Ending the session marks a
			// healthy node disconnected until it reconnects, which fails
			// placements in between, and the agent sends a fresh report on
			// its next reconcile anyway.
			slog.Warn("agent report dropped", "node", session.nodeID,
				"assignment_generation", report.AssignmentGeneration, "error", err)
			return nil
		}
		if recorded && s.reconciler != nil {
			if err := s.reconciler.Reconcile(ctx); err != nil {
				slog.Warn("reconcile after agent report failed", "node", session.nodeID, "error", err)
			}
		}
	case *orchv1alpha1.ConnectRequest_Heartbeat:
		if message.Heartbeat == nil || len(message.Heartbeat.ProtoReflect().GetUnknown()) != 0 || message.Heartbeat.GetBootId() != session.bootID {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("heartbeat has the wrong boot id"))
		}
		session.mu.Lock()
		session.rebootRequired = message.Heartbeat.GetRebootRequired()
		session.mu.Unlock()
		seenAt := s.now().UTC()
		if err := s.state.TouchAgent(ctx, session.nodeID, session.bootID, seenAt); err != nil {
			return connect.NewError(connect.CodeFailedPrecondition, err)
		}
		if usage := message.Heartbeat.GetUsage(); usage != nil {
			if len(usage.ProtoReflect().GetUnknown()) != 0 || usage.GetDiskUsedBytes() > usage.GetDiskTotalBytes() {
				return connect.NewError(connect.CodeInvalidArgument, errors.New("heartbeat usage is invalid"))
			}
			// Usage is best effort; losing one sample must not end the session.
			if err := s.state.RecordNodeUsage(ctx, session.nodeID, model.NodeUsage{
				ObservedAt: seenAt, CPUUsedMillis: usage.GetCpuUsedMillis(), MemoryUsedBytes: usage.GetMemoryUsedBytes(),
				DiskUsedBytes: usage.GetDiskUsedBytes(), DiskTotalBytes: usage.GetDiskTotalBytes(),
			}); err != nil {
				slog.Warn("record node usage failed", "node", session.nodeID, "error", err)
			}
		}
		for _, usage := range message.Heartbeat.GetAllocations() {
			if usage == nil || len(usage.ProtoReflect().GetUnknown()) != 0 || usage.GetAllocationId() == "" {
				return connect.NewError(connect.CodeInvalidArgument, errors.New("heartbeat allocation usage is invalid"))
			}
			s.autoscaler.Record(usage.GetAllocationId(), usage.GetCpuUsedMillis(), usage.GetMemoryUsedBytes(), seenAt)
		}
	case *orchv1alpha1.ConnectRequest_OperationResult:
		if message.OperationResult == nil || len(message.OperationResult.ProtoReflect().GetUnknown()) != 0 {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("operation result contains unknown fields"))
		}
		if err := s.sessions.routeOperation(session, message.OperationResult); err != nil {
			return connect.NewError(connect.CodeInvalidArgument, err)
		}
	default:
		return connect.NewError(connect.CodeInvalidArgument, errors.New("agent message type is required"))
	}
	return nil
}

func rejectUnknownMessage(message proto.Message) error {
	if message == nil || len(message.ProtoReflect().GetUnknown()) != 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("agent message contains unknown fields"))
	}
	return nil
}

func validateHello(hello *orchv1alpha1.AgentHello, nodeID string) error {
	if err := rejectUnknownMessage(hello); err != nil {
		return err
	}
	if hello.GetProtocolVersion() != agentProtocolVersion {
		return fmt.Errorf("unsupported agent protocol %q", hello.GetProtocolVersion())
	}
	if hello.GetNodeId() != nodeID {
		return errors.New("Hello node id does not match the authenticated certificate")
	}
	for name, value := range map[string]string{
		"boot id": hello.GetBootId(), "operating system": hello.GetOperatingSystem(),
		"architecture": hello.GetArchitecture(), "runtime version": hello.GetRuntimeVersion(),
		"snapshotter": hello.GetSnapshotter(),
	} {
		if strings.TrimSpace(value) == "" || len(value) > 128 {
			return fmt.Errorf("%s is required and must not exceed 128 bytes", name)
		}
	}
	for name, value := range map[string]string{
		"CNI version": hello.GetCniVersion(), "CNI plugins version": hello.GetCniPluginsVersion(),
		"Caddy version": hello.GetCaddyVersion(), "agent version": hello.GetAgentVersion(),
		"agent build id": hello.GetAgentBuildId(),
	} {
		if len(value) > 128 {
			return fmt.Errorf("%s must not exceed 128 bytes", name)
		}
	}
	if (hello.GetCachedAssignmentGeneration() == 0) != (hello.GetCachedAssignmentDigest() == "") {
		return errors.New("cached assignment generation and digest must be supplied together")
	}
	if hello.GetCachedAssignmentDigest() != "" && !validSHA256Digest(hello.GetCachedAssignmentDigest()) {
		return errors.New("cached assignment digest is invalid")
	}
	if err := model.ValidateMeshIdentity(hello.GetAdvertiseAddress(), hello.GetWireguardPublicKey(), hello.GetWireguardListenPort()); err != nil {
		return err
	}
	return nil
}

func validSHA256Digest(value string) bool {
	if len(value) != len("sha256:")+64 || !strings.HasPrefix(value, "sha256:") {
		return false
	}
	decoded, err := hex.DecodeString(strings.TrimPrefix(value, "sha256:"))
	return err == nil && len(decoded) == 32
}

func allocationReportModel(nodeID string, report *orchv1alpha1.AllocationReport, now time.Time) (model.AgentReport, error) {
	if report.GetSequence() == 0 || report.GetAssignmentGeneration() == 0 ||
		!validSHA256Digest(report.GetAssignmentDigest()) {
		return model.AgentReport{}, errors.New("allocation report sequence, assignment generation, and digest are required")
	}
	result := model.AgentReport{
		NodeID: nodeID, BootID: report.GetBootId(), Sequence: report.GetSequence(),
		AssignmentGeneration: report.GetAssignmentGeneration(), AssignmentDigest: report.GetAssignmentDigest(),
		ReportedAt: now, Allocations: make([]model.AllocationStatus, 0, len(report.GetAllocations())),
		Routes:    make([]model.RouteStatus, 0, len(report.GetRoutes())),
		TCPRoutes: make([]model.TCPRouteStatus, 0, len(report.GetTcpRoutes())),
		CronJobs:  make([]model.CronJobStatus, 0, len(report.GetCronJobs())),
		JobRuns:   make([]model.JobRunStatus, 0, len(report.GetJobRuns())),
	}
	if network := report.GetNetwork(); network != nil {
		if err := rejectUnknownMessage(network); err != nil {
			return model.AgentReport{}, err
		}
		result.Network = model.NetworkStatus{
			Generation: network.GetGeneration(), State: networkStateModel(network.GetState()),
			ClusterCIDR: network.GetClusterCidr(), NodeSubnet: network.GetNodeSubnet(), Gateway: network.GetGateway(),
			Reason: network.GetReason(), Message: network.GetMessage(), DNSState: network.GetDnsState(),
			IngressState: network.GetIngressState(), DrainingObjects: network.GetDrainingObjects(),
		}
	}
	var previousApplication, previousService, previousID string
	var previousReplica uint32
	for _, status := range report.GetAllocations() {
		if err := rejectUnknownMessage(status); err != nil {
			return model.AgentReport{}, err
		}
		if status.GetUpdatedAt() == nil || status.GetUpdatedAt().CheckValid() != nil ||
			len(status.GetReason()) > 128 || len(status.GetMessage()) > 1024 || status.GetNodeId() != "" ||
			status.GetNodeName() != "" || status.GetPlacementReason() != "" {
			return model.AgentReport{}, fmt.Errorf("allocation %q has an invalid update time", status.GetId())
		}
		if len(result.Allocations) != 0 && !allocationObservationAfter(
			previousApplication, previousService, previousReplica, previousID,
			status.GetApplication(), status.GetService(), status.GetReplica(), status.GetId(),
		) {
			return model.AgentReport{}, errors.New("allocation observations are not in strict canonical order")
		}
		item := model.AllocationStatus{
			ID: status.GetId(), Application: status.GetApplication(), Service: status.GetService(), Replica: status.GetReplica(),
			ApplicationGeneration: status.GetApplicationGeneration(), SpecDigest: status.GetSpecDigest(),
			Phase: allocationPhaseModel(status.GetPhase()), Reason: status.GetReason(), Message: status.GetMessage(),
			RestartCount: status.GetRestartCount(), UpdatedAt: status.GetUpdatedAt().AsTime(),
			HealthStatus: healthStatusModel(status.GetHealthStatus()), Address: status.GetAddress(),
			ActiveSpecDigest: status.GetActiveSpecDigest(),
			ActiveGeneration: status.GetActiveApplicationGeneration(), ActiveRevisionID: status.GetActiveRevisionId(),
			DeclaredPort: status.GetDeclaredPort(),
		}
		if status.GetReadyAt() != nil {
			if status.GetReadyAt().CheckValid() != nil {
				return model.AgentReport{}, fmt.Errorf("allocation %q has an invalid ready time", status.GetId())
			}
			readyAt := status.GetReadyAt().AsTime()
			item.ReadyAt = &readyAt
		}
		if status.GetHasExitCode() {
			exit := status.GetExitCode()
			item.ExitCode = &exit
		}
		result.Allocations = append(result.Allocations, item)
		previousApplication, previousService, previousReplica, previousID =
			item.Application, item.Service, item.Replica, item.ID
	}
	previousDomain := ""
	for _, route := range report.GetRoutes() {
		if err := rejectUnknownMessage(route); err != nil {
			return model.AgentReport{}, err
		}
		if route.GetUpdatedAt() == nil || route.GetUpdatedAt().CheckValid() != nil ||
			len(route.GetReason()) > 128 || len(route.GetMessage()) > 1024 ||
			route.GetNodeId() != "" || route.GetNodeName() != "" ||
			(previousDomain != "" && route.GetDomain() <= previousDomain) {
			return model.AgentReport{}, fmt.Errorf("route observations are not in strict canonical order or contain invalid data")
		}
		item := model.RouteStatus{
			Application: route.GetApplication(), Service: route.GetService(), Domain: route.GetDomain(),
			HTTPS: route.GetHttps(), State: routeStateModel(route.GetState()),
			CertificateState: route.GetCertificateState(), UpstreamCount: route.GetUpstreamCount(),
			Reason: route.GetReason(), Message: route.GetMessage(), UpdatedAt: route.GetUpdatedAt().AsTime(),
		}
		result.Routes = append(result.Routes, item)
		previousDomain = item.Domain
	}
	var previousPort uint32
	for _, route := range report.GetTcpRoutes() {
		if err := rejectUnknownMessage(route); err != nil {
			return model.AgentReport{}, err
		}
		if route.GetUpdatedAt() == nil || route.GetUpdatedAt().CheckValid() != nil || route.GetPublicPort() == 0 ||
			(previousPort != 0 && route.GetPublicPort() <= previousPort) || len(route.GetReason()) > 128 || len(route.GetMessage()) > 1024 ||
			route.GetNodeId() != "" || route.GetNodeName() != "" {
			return model.AgentReport{}, errors.New("TCP route observations are not in strict canonical order or contain invalid data")
		}
		result.TCPRoutes = append(result.TCPRoutes, model.TCPRouteStatus{Application: route.GetApplication(), Service: route.GetService(),
			PublicPort: route.GetPublicPort(), TargetPort: route.GetTargetPort(), State: routeStateModel(route.GetState()),
			UpstreamCount: route.GetUpstreamCount(), Reason: route.GetReason(), Message: route.GetMessage(), UpdatedAt: route.GetUpdatedAt().AsTime()})
		previousPort = route.GetPublicPort()
	}
	previousNodePort := ""
	for _, port := range report.GetNodePorts() {
		if err := rejectUnknownMessage(port); err != nil {
			return model.AgentReport{}, err
		}
		key := fmt.Sprintf("%s\x00%05d\x00%s", port.GetProtocol(), port.GetNodePort(), port.GetAllocationId())
		if port.GetUpdatedAt() == nil || port.GetUpdatedAt().CheckValid() != nil || port.GetNodePort() == 0 ||
			port.GetNodePort() > 65535 || port.GetTargetPort() == 0 || port.GetTargetPort() > 65535 ||
			(port.GetProtocol() != "tcp" && port.GetProtocol() != "udp") || port.GetAllocationId() == "" ||
			(previousNodePort != "" && key <= previousNodePort) || len(port.GetReason()) > 128 || len(port.GetMessage()) > 1024 ||
			port.GetNodeId() != "" || port.GetNodeName() != "" {
			return model.AgentReport{}, errors.New("node port observations are not in strict canonical order or contain invalid data")
		}
		result.NodePorts = append(result.NodePorts, model.NodePortStatus{Application: port.GetApplication(), Service: port.GetService(),
			AllocationID: port.GetAllocationId(), Protocol: port.GetProtocol(), NodePort: port.GetNodePort(),
			TargetPort: port.GetTargetPort(), State: routeStateModel(port.GetState()), Reason: port.GetReason(),
			Message: port.GetMessage(), UpdatedAt: port.GetUpdatedAt().AsTime()})
		previousNodePort = key
	}
	previousJob := ""
	for _, status := range report.GetCronJobs() {
		if err := rejectUnknownMessage(status); err != nil {
			return model.AgentReport{}, err
		}
		key := status.GetApplication() + "\x00" + status.GetJob()
		if status.GetUpdatedAt() == nil || status.GetUpdatedAt().CheckValid() != nil || (previousJob != "" && key <= previousJob) {
			return model.AgentReport{}, errors.New("cron job observations are not in strict canonical order or contain invalid data")
		}
		item := model.CronJobStatus{Application: status.GetApplication(), Job: status.GetJob(), SpecDigest: status.GetSpecDigest(),
			ActiveRunID: status.GetActiveRunId(), LastRunID: status.GetLastRunId(), LastState: jobRunStateModel(status.GetLastState()),
			Reason: status.GetReason(), Message: status.GetMessage(), UpdatedAt: status.GetUpdatedAt().AsTime()}
		if status.GetNextRunAt() != nil {
			if status.GetNextRunAt().CheckValid() != nil {
				return model.AgentReport{}, errors.New("cron job next run time is invalid")
			}
			next := status.GetNextRunAt().AsTime()
			item.NextRunAt = &next
		}
		result.CronJobs = append(result.CronJobs, item)
		previousJob = key
	}
	for _, status := range report.GetJobRuns() {
		if err := rejectUnknownMessage(status); err != nil {
			return model.AgentReport{}, err
		}
		if status.GetScheduledAt() == nil || status.GetScheduledAt().CheckValid() != nil || status.GetUpdatedAt() == nil || status.GetUpdatedAt().CheckValid() != nil {
			return model.AgentReport{}, errors.New("cron run observations are not in canonical recent-first order or contain invalid data")
		}
		item := model.JobRunStatus{ID: status.GetId(), Application: status.GetApplication(), Job: status.GetJob(),
			SpecDigest: status.GetSpecDigest(), ScheduledAt: status.GetScheduledAt().AsTime(), State: jobRunStateModel(status.GetState()),
			Reason: status.GetReason(), Message: status.GetMessage(), UpdatedAt: status.GetUpdatedAt().AsTime()}
		if status.GetHasExitCode() {
			value := status.GetExitCode()
			item.ExitCode = &value
		}
		if status.GetStartedAt() != nil {
			if status.GetStartedAt().CheckValid() != nil {
				return model.AgentReport{}, errors.New("cron run start time is invalid")
			}
			value := status.GetStartedAt().AsTime()
			item.StartedAt = &value
		}
		if status.GetFinishedAt() != nil {
			if status.GetFinishedAt().CheckValid() != nil {
				return model.AgentReport{}, errors.New("cron run finish time is invalid")
			}
			value := status.GetFinishedAt().AsTime()
			item.FinishedAt = &value
		}
		result.JobRuns = append(result.JobRuns, item)
	}
	previousVolume := ""
	for _, failure := range report.GetVolumeBackupFailures() {
		if err := rejectUnknownMessage(failure); err != nil {
			return model.AgentReport{}, err
		}
		key := failure.GetApplication() + "\x00" + failure.GetVolume()
		if config.ValidateApplicationName(failure.GetApplication()) != nil || config.ValidateApplicationName(failure.GetVolume()) != nil ||
			failure.GetFailedAt() == nil || failure.GetFailedAt().CheckValid() != nil || len(failure.GetMessage()) > 1024 || key <= previousVolume {
			return model.AgentReport{}, errors.New("volume backup failures are not in strict canonical order or contain invalid data")
		}
		previousVolume = key
		result.VolumeBackupFailures = append(result.VolumeBackupFailures, model.VolumeBackupFailure{
			Application: failure.GetApplication(), Volume: failure.GetVolume(), FailedAt: failure.GetFailedAt().AsTime().UTC(), Message: failure.GetMessage(),
		})
	}
	return result, nil
}

func jobRunStateModel(value orchv1alpha1.JobRunState) string {
	switch value {
	case orchv1alpha1.JobRunState_JOB_RUN_STATE_WAITING:
		return model.JobRunWaiting
	case orchv1alpha1.JobRunState_JOB_RUN_STATE_RUNNING:
		return model.JobRunRunning
	case orchv1alpha1.JobRunState_JOB_RUN_STATE_SUCCEEDED:
		return model.JobRunSucceeded
	case orchv1alpha1.JobRunState_JOB_RUN_STATE_FAILED:
		return model.JobRunFailed
	case orchv1alpha1.JobRunState_JOB_RUN_STATE_TIMED_OUT:
		return model.JobRunTimedOut
	case orchv1alpha1.JobRunState_JOB_RUN_STATE_SKIPPED:
		return model.JobRunSkipped
	default:
		return ""
	}
}

func allocationObservationAfter(previousApplication, previousService string, previousReplica uint32, previousID,
	application, service string, replica uint32, id string,
) bool {
	if application != previousApplication {
		return application > previousApplication
	}
	if service != previousService {
		return service > previousService
	}
	if replica != previousReplica {
		return replica > previousReplica
	}
	return id > previousID
}

func allocationPhaseModel(phase orchv1alpha1.AllocationPhase) string {
	switch phase {
	case orchv1alpha1.AllocationPhase_ALLOCATION_PHASE_PENDING:
		return model.AllocationPending
	case orchv1alpha1.AllocationPhase_ALLOCATION_PHASE_PULLING:
		return model.AllocationPulling
	case orchv1alpha1.AllocationPhase_ALLOCATION_PHASE_STARTING:
		return model.AllocationStarting
	case orchv1alpha1.AllocationPhase_ALLOCATION_PHASE_RUNNING:
		return model.AllocationRunning
	case orchv1alpha1.AllocationPhase_ALLOCATION_PHASE_STOPPED:
		return model.AllocationStopped
	case orchv1alpha1.AllocationPhase_ALLOCATION_PHASE_BACKOFF:
		return model.AllocationBackoff
	case orchv1alpha1.AllocationPhase_ALLOCATION_PHASE_FAILED:
		return model.AllocationFailed
	default:
		return ""
	}
}

func healthStatusModel(status orchv1alpha1.HealthStatus) string {
	switch status {
	case orchv1alpha1.HealthStatus_HEALTH_STATUS_NOT_CONFIGURED:
		return model.HealthNotConfigured
	case orchv1alpha1.HealthStatus_HEALTH_STATUS_CHECKING:
		return model.HealthChecking
	case orchv1alpha1.HealthStatus_HEALTH_STATUS_READY:
		return model.HealthReady
	case orchv1alpha1.HealthStatus_HEALTH_STATUS_UNHEALTHY:
		return model.HealthUnhealthy
	default:
		return ""
	}
}

func networkStateModel(status orchv1alpha1.NetworkState) string {
	switch status {
	case orchv1alpha1.NetworkState_NETWORK_STATE_PENDING:
		return model.NetworkPending
	case orchv1alpha1.NetworkState_NETWORK_STATE_READY:
		return model.NetworkReady
	case orchv1alpha1.NetworkState_NETWORK_STATE_FAILED:
		return model.NetworkFailed
	default:
		return ""
	}
}

func routeStateModel(status orchv1alpha1.RouteState) string {
	switch status {
	case orchv1alpha1.RouteState_ROUTE_STATE_PENDING:
		return model.RoutePending
	case orchv1alpha1.RouteState_ROUTE_STATE_ACTIVE:
		return model.RouteActive
	case orchv1alpha1.RouteState_ROUTE_STATE_FAILED:
		return model.RouteFailed
	default:
		return ""
	}
}

func streamReceiveError(err error) error {
	if connect.CodeOf(err) != connect.CodeUnknown {
		return err
	}
	return connect.NewError(connect.CodeUnavailable, errors.New("agent stream closed"))
}

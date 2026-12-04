package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/poteto/noodle/config"
	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/execution"
	"github.com/poteto/noodle/internal/lockfile"
	"github.com/poteto/noodle/internal/loopview"
	"github.com/poteto/noodle/internal/procx"
	"github.com/poteto/noodle/loop"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/spf13/cobra"
)

const hostProtocol = "noodle-host-v1"

type hostReceipt struct {
	Schema             int                `json:"schema"`
	Protocol           string             `json:"protocol"`
	HostPID            int                `json:"host_pid"`
	HostInstanceID     string             `json:"host_instance_id"`
	ContextID          string             `json:"context_id"`
	ProjectDir         string             `json:"project_dir"`
	ContextState       string             `json:"context_state"`
	Mode               string             `json:"mode"`
	ConfigPath         string             `json:"config_path"`
	ConfigSHA256       string             `json:"config_sha256"`
	BinaryPath         string             `json:"binary_path"`
	BinarySHA256       string             `json:"binary_sha256"`
	RequestID          string             `json:"request_id"`
	HostDir            string             `json:"host_dir"`
	CleanupCompleted   bool               `json:"cleanup_completed,omitempty"`
	HoldHostRetirement bool               `json:"hold_host_retirement,omitempty"`
	TerminalCause      loop.TerminalCause `json:"terminal_cause,omitempty"`
	AdmissionRefusal   string             `json:"admission_refusal"`
	OwnerBinding       *hostOwnerBinding  `json:"owner_binding,omitempty"`
}

type hostResponse struct {
	hostReceipt
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

type hostRequest struct {
	CodeOnly                   *selectedCodeOffer                  `json:"code_only,omitempty"`
	AdmissionTargetRoot        string                              `json:"admission_target_root"`
	AdmissionConfigPath        string                              `json:"admission_config_path"`
	ExpectedVersion            string                              `json:"expected_version"`
	ReadbackOrderID            string                              `json:"readback_order_id"`
	ReadbackSessionID          string                              `json:"readback_session_id"`
	ReadbackRequest            loopruntime.SessionReadbackFileRef  `json:"readback_request"`
	ArchiveRecoveryDisposition *loopruntime.SessionReadbackFileRef `json:"archive_recovery_disposition,omitempty"`
	Operation                  string                              `json:"operation"`
	ProjectDir                 string                              `json:"project_dir"`
	ContextID                  string                              `json:"context_id"`
	RequiredHostInstanceID     string                              `json:"required_host_instance_id"`
	InstanceID                 string                              `json:"instance_id"`
	ConfigPath                 string                              `json:"config_path"`
	ConfigSHA256               string                              `json:"config_sha256"`
	Mode                       string                              `json:"mode"`
	Environment                []string                            `json:"environment,omitempty"`
	BinarySHA256               string                              `json:"binary_sha256"`
	RequestID                  string                              `json:"request_id"`
	ResidentSpec               *admission.ResidentSpec             `json:"resident_spec,omitempty"`
	ResidentID                 string                              `json:"resident_id,omitempty"`
	Apply                      bool                                `json:"apply,omitempty"`
	CleanupCompleted           bool                                `json:"cleanup_completed,omitempty"`
	HoldHostRetirement         bool                                `json:"hold_host_retirement,omitempty"`
	RequestFile                string                              `json:"-"`
	HostDir                    string                              `json:"-"`
	AdoptCurrentProfile        bool                                `json:"adopt_current_profile,omitempty"`
	ArchivedCheckoutRetirement *archivedCheckoutRelease            `json:"archived_checkout_retirement,omitempty"`
	RejectedReviewAdoption     *loopruntime.SessionReadbackFileRef `json:"rejected_review_adoption,omitempty"`
	ControllerOnly             bool                                `json:"controller_only,omitempty"`
	DispatchBlocked            string                              `json:"dispatch_blocked,omitempty"`
	AdmissionSHA               string                              `json:"admission_binary_sha256,omitempty"`
	AdmissionPath              string                              `json:"admission_binary_path,omitempty"`
	RoundSource                string                              `json:"round_source,omitempty"`
	RoundState                 *loop.HostContinuation              `json:"round_state,omitempty"`
	FixtureManifest            *admission.FixtureManifest          `json:"fixture_manifest,omitempty"`
	NativeConsumer             bool                                `json:"native_consumer,omitempty"`
	ConsumerLease              string                              `json:"consumer_lease,omitempty"`
	peerPID                    int
	peerError                  error
}

type hostRuntime interface {
	Run(context.Context) error
	Cycle(context.Context) error
	Release(context.Context) error
	Cleanup(context.Context, bool) error
	CleanupAutomatic(context.Context) error
	Ready() <-chan struct{}
	Shutdown()
	FinishOnce() error
	TerminalCause() loop.TerminalCause
}

type hostContext struct {
	receipt        hostReceipt
	request        hostRequest
	runtime        hostRuntime
	done           chan error
	cancel         context.CancelFunc
	lock           *lockfile.Lock
	failed         bool
	finalizing     bool
	finalized      bool
	releaseErr     error
	receiptSaved   bool
	openShell      bool
	environmentSHA string
	execution      *execution.Context
}

type noodleHost struct {
	sourceService           *loopruntime.SessionReadbackFileRef
	sourceServiceDiagnostic string
	sourceServiceScope      *hostOperatorNativeScope
	dir                     string
	instanceID              string
	binaryPath              string
	binarySHA               string
	webURL                  string
	receipts                []hostReceipt
	contexts                map[string]*hostContext
	completed               chan string
	budget                  *admission.Budget
	residents               *admission.Residents
	openShell               *loopruntime.OpenShellGateway
	openShellProfile        *loopruntime.OpenShellProfile
	blocked                 bool
	completedRetirement     bool
	shutdown                *hostShutdown
	codeOnlyResult          <-chan error
	newRuntime              func(string, string, config.Config, loop.Dependencies) hostRuntime
	prepareContext          hostPreparationReader
	rolling                 *hostRolling
}

func newHostCmd(app *App) *cobra.Command {
	cmd := &cobra.Command{Use: "host", Short: "Manage the persistent Noodle Host and its rolling versions"}
	cmd.AddCommand(newHostResourcesCmd(app), newHostGoalEnsureCmd(), newHostGoalTemplateCmd(), newHostControlCmd(), newHostAdmissionReadbackCmd(app), newHostAdmissionTransferCmd(app), newHostAdmissionTransferReadbackCmd())
	cmd.AddCommand(newHostRollingCmd())
	cmd.AddCommand(newHostRestrictedCmd())
	cmd.AddCommand(newHostRebuildCmd())
	cmd.AddCommand(newHostCleanupCmd(app))
	cmd.AddCommand(newHostRejectedReviewHandoffCmd(app))
	cmd.AddCommand(newHostEmptyRetirementCmd(), newHostCompletedRetirementCmd(), newHostControlRetirementCmd())
	cmd.AddCommand(newHostOfflineRetentionCmd())
	cmd.AddCommand(newHostRecoverCmd(app))
	cmd.AddCommand(newHostViewsCmd())
	cmd.AddCommand(newHostContextsCmd())
	task := &cobra.Command{Use: "task", Short: "Read native task dispatch capabilities"}
	task.AddCommand(&cobra.Command{Use: "capabilities", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"schema_version": 2, "runtime_admitted_orders": true, "config_key": "runtime.admitted_orders", "return_handoff_version": 1, "empty_unrestricted": true, "scope": "runtime_dispatch"})
	}})
	task.AddCommand(&cobra.Command{Use: "review-capabilities", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"schema_version": 1, "local_task_review_recovery": true, "candidate_bound_merge": true, "local_task_merge_recovery": true, "local_task_completion_recovery": true, "local_task_completion_recovery_version": 2, "local_task_roles": 1, "local_task_directory_scope": 1, "openshell_local_task_review": 1, "openshell_instruction_materialization": 1, "openshell_role_tool_payload": 1, "openshell_saved_progress_attempt": 1, "local_task_worktree_custody": 1, "openshell_progress_maintenance": 1})
	}})
	task.AddCommand(newHostSessionReadbackCmd(app), newHostSavedProgressCmd(app, false), newHostSavedProgressCmd(app, true))
	task.AddCommand(newHostCandidateReadbackCmd(), newHostSourceAuthPlanCmd(), newHostSettledStatusCmd(app))
	cmd.AddCommand(task)
	cmd.AddCommand(&cobra.Command{Use: "capabilities", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(hostCapabilities(runtime.GOOS))
	}})
	cmd.AddCommand(&cobra.Command{Use: "serve", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return serveHost(ctx)
	}})
	for _, operation := range []string{"attach", "once", "status", "detach"} {
		var mode, contextID, instanceID, requiredInstanceID, configSHA, requestFile, configPath string
		var cleanupCompleted, holdHostRetirement, offlineReadback bool
		child := &cobra.Command{Use: operation, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			if offlineReadback {
				if requestFile == "" || cmd.Flags().Changed("context-id") || cmd.Flags().Changed("instance-id") ||
					cmd.Flags().Changed("config-sha256") || cmd.Flags().Changed("mode") {
					return errors.New("offline original readback requires only the native --request-file")
				}
				return json.NewEncoder(cmd.OutOrStdout()).Encode(observeOfflineHostRequest(app.projectDir, requestFile))
			}
			if cmd.Flags().Changed("require-existing-instance") && requiredInstanceID == "" {
				return errors.New("required original Host instance is empty")
			}
			req := hostRequest{Operation: operation, ProjectDir: app.projectDir, Mode: mode, ContextID: contextID, InstanceID: instanceID, RequiredHostInstanceID: requiredInstanceID, ConfigPath: configPath, ConfigSHA256: configSHA, RequestFile: requestFile, CleanupCompleted: cleanupCompleted, HoldHostRetirement: holdHostRetirement}
			response := callHost(cmd.Context(), req)
			if err := json.NewEncoder(cmd.OutOrStdout()).Encode(response); err != nil {
				return err
			}
			if response.Error != "" {
				return errors.New(response.Error)
			}
			return nil
		}}
		child.Flags().StringVar(&requestFile, "request-file", "", "Native request binding file")
		if operation == "attach" || operation == "once" {
			child.Flags().StringVar(&requiredInstanceID, "require-existing-instance", "", "Require this original running Host; never start a replacement")
			child.Flags().StringVar(&configPath, "config-file", "", "Exact absolute task config source (repository config remains unchanged)")
		}
		if operation == "attach" {
			child.Flags().BoolVar(&cleanupCompleted, "cleanup-completed", false, "Release completed task runtime automatically; preserve manual migration holds")
			child.Flags().BoolVar(&holdHostRetirement, "hold-host-retirement", false, "Leave Goal Host retirement to its explicit owner after completed context cleanup")
		}
		if operation != "detach" {
			child.Flags().StringVar(&mode, "mode", "", "Run mode")
		}
		if operation == "status" || operation == "detach" {
			child.Flags().StringVar(&contextID, "context-id", "", "Native context identity")
			child.Flags().StringVar(&instanceID, "instance-id", "", "Native host instance identity")
		}
		if operation == "status" {
			child.Flags().StringVar(&configSHA, "config-sha256", "", "Original config digest for lost response lookup")
			child.Flags().BoolVar(&offlineReadback, "offline-readback", false, "Observe the original accepted request after Host loss without changing custody")
		}
		cmd.AddCommand(child)
	}
	return cmd
}

// Capabilities describe implemented, fail-closed protocol paths. They do not
// certify a deployment, activate an operator policy, or replace native acceptance.
func hostCapabilities(platform string) map[string]any {
	machineMonitor := 0
	if platform == "darwin" {
		machineMonitor = 1
	}
	force := 1
	if platform == "windows" {
		force = 0
	}
	rolling := 0
	if platform == "darwin" || platform == "linux" {
		rolling = 1
	}
	sourceService := 0
	if platform == "darwin" && procx.NativeFixtureControlAvailable() {
		sourceService = 1
	}
	return map[string]any{"schema": 1, "protocol": hostProtocol, "stateless_fixture_recovery": 1, "resident_request_binding": 1, "restricted_host_maintenance": 1, "existing_instance_admission": 1, "unaccepted_admission_transfer_readback": 1, "native_consumer_leases": 1, "native_consumer_worktrees": 1, "shared_service_adapter": "stateless_fixtures_only", "completed_context_cleanup": 1, "completed_checkout_test_inventory": rolling, "completed_host_retirement": rolling, "completed_host_retirement_hold": rolling, "completed_host_retirement_commit_scope": rolling, "selected_code_only_retirement": rolling, "offline_code_only_retirement": rolling, "offline_code_only_external_request": rolling, "offline_code_only_test_inventory": rolling, "settled_request_readback": rolling, "external_task_config": 1, "resident_force_after_grace": force, "local_task_interrupt_custody": 1, "codex_native_runtime": force, "safe_host_switch": 0, "rolling_host_version": rolling, "shared_worker_quota": rolling, "openshell_pool_owner": rolling, "openshell_custody_version": 5, "openshell_session_readback_observer": sourceService, "openshell_rejected_review_handoff_readback": sourceService, "openshell_rejected_review_handoff_release": sourceService, "openshell_rejected_review_handoff_adoption": sourceService, "openshell_session_archive_streams": 1, "source_service_restore": sourceService, "source_service_upgrade": sourceService, "openshell_custody_versions": []int{4, 5, 6, 7}, "openshell_credential_delivery": 1, "gateway_host_handover": 1, "gateway_custody_release": 3, "worker_admission_policy": admission.WorkerAdmissionPolicy, "machine_worker_admission": 1, "machine_admission_policy": admission.MachineAdmissionPolicy, "machine_native_sample": machineMonitor, "machine_filesystem_sample": rolling, "machine_pre_control_admission": 1, "machine_preparation_observation_window_seconds": int(admission.MaxPreparationObservationWindow / time.Second), "machine_gc_release": 1, "machine_safe_pause": 0, "local_task_branch_retention": 1, "offline_original_request_readback": 1, "openshell_archive_recovery_local_branch_cleanup": rolling}
}

func hostDirectory() (string, error) {
	dir := os.Getenv("NOODLE_HOST_DIR")
	if dir == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(cache, "noodle", "host")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("host directory is not a real directory")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return "", err
	}
	return dir, nil
}

func hostDigest(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }
func hostID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(id[:]), nil
}
func hostError(status string, err error) hostResponse {
	return hostResponse{hostReceipt: hostReceipt{Schema: 1, Protocol: hostProtocol}, Status: status, Error: err.Error()}
}

func readHostConfig(dir string) ([]byte, error) {
	data, err := os.ReadFile(filepath.Join(dir, config.DefaultConfigPath))
	if os.IsNotExist(err) {
		return nil, nil
	}
	return data, err
}

func readHostRequestConfig(req hostRequest) ([]byte, error) {
	if req.ConfigPath != "" {
		return config.ReadExplicitSource(req.ConfigPath)
	}
	return readHostConfig(req.ProjectDir)
}

func ensureHostVersion(ctx context.Context, binary, root string) error {
	if hostCapabilities(runtime.GOOS)["rolling_host_version"] == 0 {
		return startHostProcess(ctx, binary, root)
	}
	return ensureRollingHost(ctx, binary, root)
}

// Explicit standalone serve remains controllable by its exact original binary.
// This does not migrate a legacy Host or start an independent second budget.
func sameUnpooledHost(ctx context.Context, root, digest string) bool {
	raw, err := nativeHostRPC(ctx, root, hostRequest{Operation: "resources"})
	var current struct {
		Protocol string `json:"protocol"`
		Binary   string `json:"binary_sha256"`
		Rolling  int    `json:"rolling_host_version"`
	}
	return err == nil && json.Unmarshal(raw, &current) == nil && current.Protocol == hostProtocol && current.Binary == digest && current.Rolling == 0
}

func startHostProcess(ctx context.Context, path, dir string) error {
	lock, err := lockfile.TryLock(filepath.Join(dir, "launch.lock"))
	if err != nil {
		return fmt.Errorf("host launch is already in progress: %w", err)
	}
	defer lock.Close()
	if conn, err := net.DialTimeout("unix", filepath.Join(dir, "host.sock"), time.Second); err == nil {
		conn.Close()
		return nil
	}
	probe, err := lockfile.TryLock(filepath.Join(dir, "host.lock"))
	if err != nil {
		return fmt.Errorf("host lock is held but socket is unavailable: %w", err)
	}
	probe.Close()
	log, err := os.OpenFile(filepath.Join(dir, "host.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(path, "host", "serve")
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.Env = hostBaselineEnvironment(dir)
	cmd.Dir = dir
	detachHostProcess(cmd)
	if err = cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("host startup timed out; inspect host.log before retry")
		case <-ticker.C:
			conn, err := net.DialTimeout("unix", filepath.Join(dir, "host.sock"), 100*time.Millisecond)
			if err == nil {
				conn.Close()
				return nil
			}
		}
	}
}

func serveHost(shutdownRequested context.Context) error {
	return serveHostWithSampler(shutdownRequested, admission.NewSampler())
}

func serveHostWithSampler(shutdownRequested context.Context, sampler admission.Sampler, preparation ...hostPreparationReader) error {
	if len(preparation) == 0 || preparation[0] == nil {
		if err := verifyServingResident(shutdownRequested); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(shutdownRequested))
	defer cancel()
	dir, err := hostDirectory()
	if err != nil {
		return err
	}
	lock, err := hostGenerationFence(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	path, err := os.Executable()
	if err != nil {
		return err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if err := verifyProgressMaintenanceTransactions(dir); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	id, err := hostID()
	if err != nil {
		return err
	}
	if generation := os.Getenv("NOODLE_HOST_GENERATION"); generation != "" {
		if !validPoolID(generation) {
			return errors.New("invalid native Host generation")
		}
		id = generation
	}
	budget, err := newHostBudget()
	if err != nil {
		return err
	}
	samplerDone := make(chan struct{})
	go func() { defer close(samplerDone); budget.Run(ctx, sampler) }()
	defer func() { cancel(); <-samplerDone }()
	h := &noodleHost{budget: budget, contexts: make(map[string]*hostContext), completed: make(chan string, 16), dir: dir, instanceID: id, binaryPath: path, binarySHA: hostDigest(data), newRuntime: func(dir, bin string, cfg config.Config, deps loop.Dependencies) hostRuntime {
		return loop.New(dir, bin, cfg, deps)
	}}
	if len(preparation) != 0 {
		h.prepareContext = preparation[0]
	}
	h.residents, err = admission.OpenResidents(dir)
	if err != nil {
		return err
	}
	h.residents.BindBudget(budget)
	if err := h.loadReceipts(); err != nil {
		return err
	}
	if err := h.joinRolling(); err != nil {
		return err
	}
	h.bindMachineCapacity()
	if h.rolling != nil {
		defer h.rolling.fence.Close()
	}
	socket := filepath.Join(dir, "host.sock")
	if err = os.Remove(socket); err != nil && !os.IsNotExist(err) {
		return err
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer listener.Close()
	defer os.Remove(socket)
	if err = os.Chmod(socket, 0600); err != nil {
		return err
	}
	type call struct {
		request hostRequest
		reply   chan any
	}
	calls := make(chan call)
	web, url, webDone, err := startHostWeb(dir, contextOwnerIdentity{h.instanceID, h.binarySHA, h.dir}, func(requestCtx context.Context, view *loopview.View) error {
		requestCtx, stop := context.WithTimeout(requestCtx, 2*time.Second)
		defer stop()
		read := call{hostRequest{Operation: "view_resources"}, make(chan any, 1)}
		select {
		case calls <- read:
		case <-requestCtx.Done():
			return requestCtx.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case value := <-read.reply:
			observation, ok := value.(hostViewObservation)
			if !ok {
				return errors.New("Host view observation type invalid")
			}
			return enrichHostView(dir, view, observation)
		case <-requestCtx.Done():
			return requestCtx.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err != nil {
		return fmt.Errorf("start Host readonly web: %w", err)
	}
	h.webURL = url
	defer web.Close()
	if err := h.startSourceService(ctx); err != nil {
		return err
	}
	go func() { <-ctx.Done(); listener.Close() }()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
				var req hostRequest
				if err := json.NewDecoder(io.LimitReader(conn, 4<<20)).Decode(&req); err != nil {
					return
				}
				req.peerPID, req.peerError = procx.PeerPID(conn)
				if req.Operation == archiveRecoveryReclaimRequest {
					_ = conn.SetDeadline(time.Now().Add(archiveRecoveryReclaimTimeout))
				}
				c := call{req, make(chan any, 1)}
				select {
				case calls <- c:
				case <-ctx.Done():
					return
				}
				select {
				case response := <-c.reply:
					_ = json.NewEncoder(conn).Encode(response)
				case <-ctx.Done():
				}
			}()
		}
	}()
	shutdownSignal := shutdownRequested.Done()
	var finalized <-chan hostShutdownResult
	beginShutdown := func() {
		h.beginShutdown(ctx)
		shutdownSignal = nil
		finalized = h.shutdown.results
	}
	switchTick := time.NewTicker(time.Second)
	defer switchTick.Stop()
	for {
		if h.shutdown != nil {
			if err := h.shutdownReady(); err == nil {
				if err := h.saveResidentExitWitness(); err != nil {
					return err
				}
				h.releaseShutdownLocks()
				return nil
			} else {
				h.shutdown.diagnostic = err.Error()
			}
		}
		select {
		case <-shutdownSignal:
			beginShutdown()
		case err := <-h.codeOnlyResult:
			h.codeOnlyResult = nil
			if err == nil {
				beginShutdown()
			} else {
				fmt.Fprintln(os.Stderr, "code-only retirement requires original readback:", err)
			}
		case result := <-finalized:
			h.applyShutdownResult(result)
		case <-switchTick.C:
			h.reconcileFixtureLifecycle(ctx)
			if h.shutdown == nil && h.codeOnlyResult == nil && h.rolling != nil && h.sourceService == nil && h.advanceRolling(ctx) {
				if err := h.saveResidentExitWitness(); err != nil {
					return err
				}
				return nil
			}
		case err := <-webDone:
			if err != nil {
				fmt.Fprintf(os.Stderr, "Host readonly web stopped: %v\n", err)
			}
			h.webURL = ""
			webDone = nil
		case <-h.residents.Released():
			if h.shutdown != nil {
				continue
			}
			if err := h.closeIdleOpenShell(); err != nil {
				fmt.Fprintln(os.Stderr, "OpenShell gateway custody retained:", err)
			}
			h.cleanupAutomaticContexts(ctx)
			h.advanceCompletedGoalRetirement()
		case id := <-h.completed:
			if c := h.contexts[id]; c != nil && c.done != nil {
				select {
				case err := <-c.done:
					h.completeContext(c, err)
				default:
				}
			}
		case call := <-calls:
			if shutdownSignal != nil && shutdownRequested.Err() != nil {
				beginShutdown()
			}
			if h.sourceService != nil {
				switch call.request.Operation {
				case "source_service_readback":
					call.reply <- h.sourceServiceReadback(ctx)
				case "resources":
					call.reply <- h.resources()
				case "view_resources":
					call.reply <- hostViewObservation{Resources: h.viewResources(), Receipts: []hostReceipt{}}
				default:
					call.reply <- hostError("refused", errors.New("Source service generation retains held business requests; task and queue mutations are disabled"))
				}
				continue
			}
			if h.codeOnlyResult != nil {
				switch call.request.Operation {
				case "resources", "status":
				default:
					call.reply <- hostError("refused", errors.New("selected code-only retirement is in progress"))
					continue
				}
			}
			if h.shutdown != nil && h.handleShutdownCall(call.request, call.reply) {
				continue
			}
			if call.request.Operation == "view_resources" {
				receipts := make([]hostReceipt, 0, len(h.contexts))
				for _, context := range h.contexts {
					receipts = append(receipts, context.receipt)
				}
				call.reply <- hostViewObservation{Resources: h.viewResources(), Receipts: receipts}
				continue
			}
			if call.request.Operation == hostCodeOnlyOperation {
				err := h.startSelectedCodeRetirement(ctx, call.request)
				if err != nil {
					call.reply <- hostError("refused", err)
				} else {
					call.reply <- hostResponse{Status: "pending"}
				}
				continue
			}
			if call.request.Operation == "task_interruption_inspect" || call.request.Operation == "task_new_attempt" {
				call.reply <- h.savedProgress(ctx, call.request)
				continue
			}
			if call.request.Operation == "task_session_readback" {
				call.reply <- h.sessionReadback(ctx, call.request)
				continue
			}
			if call.request.Operation == archiveRecoveryReclaimRequest {
				taskCtx, cancel := context.WithTimeout(ctx, archiveRecoveryReclaimTimeout)
				result := h.reclaimArchiveRecovery(taskCtx, call.request)
				cancel()
				call.reply <- result
				continue
			}
			for _, c := range h.contexts {
				if c.done == nil {
					continue
				}
				select {
				case err := <-c.done:
					h.completeContext(c, err)
				default:
				}
			}
			if forwarded, ok := h.forwardRolling(ctx, call.request); ok {
				call.reply <- forwarded
				continue
			}
			if call.request.Operation == "round_reconcile" {
				call.reply <- h.reconcileRollingRound(call.request)
			} else if call.request.Operation == "round_prepare" {
				call.reply <- h.prepareRollingRebuild(ctx, call.request)
			} else if call.request.Operation == "round_rebuild" {
				call.reply <- h.rebuildRollingContext(ctx, call.request)
			} else if call.request.Operation == "round_admit" {
				call.reply <- h.rollingRound(ctx, call.request)
			} else if call.request.Operation == "cleanup_all" {
				call.reply <- h.cleanupContexts(ctx, call.request)
			} else if strings.HasPrefix(call.request.Operation, "resident_") {
				call.reply <- h.residentOperation(ctx, call.request)
			} else if call.request.Operation == "admission_readback" {
				call.reply <- h.admissionReadback(call.request)
			} else if call.request.Operation == "admission_transfer" {
				call.reply <- h.admissionTransfer(ctx, call.request)
			} else if call.request.Operation == "resources" {
				call.reply <- h.resources()
			} else {
				call.reply <- h.handle(ctx, call.request)
			}
		}
	}
}

func (h *noodleHost) save() error {
	data, err := json.MarshalIndent(h.receipts, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(h.dir, "receipts.*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(h.dir, "receipts.json"))
}

func offlineHostStatus(dir string, req hostRequest, dialErr error) hostResponse {
	data, err := os.ReadFile(filepath.Join(dir, "receipts.json"))
	if err != nil {
		return hostError("host_unavailable", dialErr)
	}
	var receipts []hostReceipt
	if err := json.Unmarshal(data, &receipts); err != nil {
		return hostError("unknown_effect", err)
	}
	if ambiguousHostLookup(req, receipts) {
		return hostError("ambiguous", errors.New("multiple contexts match; use request-file or context identity"))
	}
	for i := len(receipts) - 1; i >= 0; i-- {
		r := receipts[i]
		if !hostReceiptMatches(req, r) {
			continue
		}
		if r.ContextState == "detached" {
			return hostReceiptResult(r)
		}
		return hostResponse{r, "unknown_effect", "host is unavailable; the persisted context was not detached"}
	}
	return hostError("not_found", errors.New("context identity was not found"))
}

func (h *noodleHost) handle(ctx context.Context, req hostRequest) hostResponse {
	if forwarded, ok := h.forwardRolling(ctx, req); ok {
		if response, ok := forwarded.(hostResponse); ok {
			return response
		}
		raw, err := json.Marshal(forwarded)
		var response hostResponse
		if err != nil || json.Unmarshal(raw, &response) != nil {
			return hostError("unknown_effect", errors.New("original forwarded Host response unavailable"))
		}
		return response
	}
	if req.RequiredHostInstanceID != "" && req.RequiredHostInstanceID != h.instanceID {
		if response, ok := h.historicalHostDeferral(req); ok {
			return response
		}
		return hostError("refused", errors.New("required original Host instance differs; no admission attempted"))
	}
	if h.rolling != nil && req.RequestID != "" {
		p, err := readHostPool(h.rolling.root)
		if err != nil {
			return hostError("unknown_effect", err)
		}
		if owner, ok := p.Owners[req.RequestID]; ok && owner.Current.HostInstanceID == h.instanceID && hostReceiptMatches(req, owner.Original) {
			req.BinarySHA256 = h.binarySHA
		}
	}

	if req.Operation == "cleanup" && req.Apply && req.InstanceID != h.instanceID {
		return hostError("refused", errors.New("cleanup Host instance changed; inspect before applying"))
	}
	if req.Operation == "cleanup" && req.RequestID == "" {
		return hostError("refused", errors.New("cleanup requires the original request binding"))
	}
	if req.Operation == "once" {
		req.Mode = "manual"
	}
	if req.BinarySHA256 != h.binarySHA && req.Operation != "status" && req.Operation != "detach" && req.Operation != "cleanup" {
		return hostError("binary_mismatch", errors.New("client and host binaries differ"))
	}
	if req.Operation == "status" || req.Operation == "detach" || req.Operation == "cleanup" {
		if ambiguousHostLookup(req, h.receipts) {
			return hostError("ambiguous", errors.New("multiple contexts match; use request-file or context identity"))
		}
		for i := len(h.receipts) - 1; i >= 0; i-- {
			r := h.receipts[i]
			if !hostReceiptMatches(req, r) {
				continue
			}
			// finish retains the current context when saving its detached receipt
			// fails. Only earlier detached contexts are already durable.
			c := h.contexts[r.ContextID]
			if r.ContextState == "detached" && c == nil {
				if req.BinarySHA256 != r.BinarySHA256 || (req.BinarySHA256 != h.binarySHA && req.RequestID == "" && req.ContextID == "") {
					return hostError("binary_mismatch", errors.New("historical readback requires the original binary and exact context or request identity"))
				}
				return hostReceiptResult(r)
			}
			if req.BinarySHA256 != h.binarySHA {
				return hostError("binary_mismatch", errors.New("client and host binaries differ"))
			}
			if h.blocked || (c != nil && c.failed) || (c == nil && r.ContextState != "detached") {
				return hostResponse{r, "unknown_effect", "prior context is unresolved; no replay was attempted"}
			}
			if req.Operation == "status" || r.ContextState == "detached" {
				return hostReceiptResult(r)
			}
			if c == nil {
				return hostResponse{r, "stale_context", "context is no longer owned by this host"}
			}
			releaseCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			var releaseErr error
			if req.Operation == "cleanup" {
				releaseErr = c.runtime.Cleanup(releaseCtx, req.Apply)
			} else {
				releaseErr = c.runtime.Release(releaseCtx)
			}
			if err := releaseErr; err != nil {
				status := "unknown_effect"
				if errors.Is(err, loop.ErrReleaseBusy) {
					status = "busy"
				}
				return hostResponse{r, status, err.Error()}
			}
			if req.Operation == "cleanup" && !req.Apply {
				return hostResponse{r, "eligible", ""}
			}
			select {
			case err := <-c.done:
				h.finish(c, err)
			case <-releaseCtx.Done():
				return hostResponse{r, "unknown_effect", releaseCtx.Err().Error()}
			}
			if h.blocked || c.failed {
				return hostResponse{h.receipts[i], "unknown_effect", "context cleanup or receipt persistence failed"}
			}
			return hostResponse{h.receipts[i], "ok", ""}
		}
		return hostError("not_found", errors.New("context identity was not found"))
	}
	if h.rolling != nil && h.rolling.retiring && req.Operation != "status" {
		return hostError("busy", errors.New("Host switch is draining; original contexts remain queryable"))
	}
	if req.Operation != "attach" && req.Operation != "once" {
		return hostError("refused", errors.New("unsupported host operation"))
	}
	if req.RequestID == "" {
		return hostError("refused", errors.New("native request identity is missing"))
	}
	for _, r := range h.receipts {
		if r.RequestID != req.RequestID {
			continue
		}
		if r.ProjectDir != req.ProjectDir || r.ConfigSHA256 != req.ConfigSHA256 || r.ConfigPath != req.ConfigPath ||
			r.Mode != req.Mode || r.CleanupCompleted != req.CleanupCompleted || r.HoldHostRetirement != req.HoldHostRetirement {
			return hostError("refused", errors.New("request identity has conflicting bindings"))
		}
		c := h.contexts[r.ContextID]
		if c != nil && hostDigest([]byte(strings.Join(req.Environment, "\x00"))) != c.environmentSHA {
			return hostResponse{r, "busy", "request environment differs from active context"}
		}
		if h.blocked || (c != nil && c.failed) || (c == nil && r.ContextState != "detached") {
			return hostResponse{r, "unknown_effect", "original request has an unresolved context"}
		}
		return hostReceiptResult(r)
	}
	if req.HoldHostRetirement {
		binding, _, err := admissionBinding(req)
		if err != nil || req.Operation != "attach" || req.Mode != "manual" || !req.CleanupCompleted ||
			h.rolling == nil || req.ReadbackRequest.Path == "" || req.RequiredHostInstanceID != h.instanceID ||
			binding.HostDir != h.controlRoot() || binding.RequiredHostInstanceID != h.instanceID {
			return hostError("refused", errors.New("retirement hold requires the original bound manual cleanup admission"))
		}
	}
	if h.blocked {
		return h.recordAdmissionRefusal(req, hostError("unknown_effect", errors.New("prior active or failed context requires readback; attach refused")))
	}
	if len(h.contexts) >= 16 {
		return hostError("busy", errors.New("host context limit reached (16)"))
	}
	for _, c := range h.contexts {
		if c.receipt.ProjectDir == req.ProjectDir {
			return hostResponse{c.receipt, "busy", "project already has an attached context"}
		}
	}

	return h.attachRolling(ctx, req, nil)
}

func hostBaselineEnvironment(dir string) []string {
	result := []string{"NOODLE_HOST_DIR=" + dir}
	for _, key := range []string{"HOME", "PATH", "TMPDIR", "TMP", "TEMP", "LANG", "LC_ALL", "USER", "LOGNAME", "SystemRoot", "WINDIR"} {
		if value, ok := os.LookupEnv(key); ok {
			result = append(result, key+"="+value)
		}
	}
	return result
}

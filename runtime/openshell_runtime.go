package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/poteto/noodle/dispatcher"
	"github.com/poteto/noodle/internal/filex"
	"github.com/poteto/noodle/internal/guestprogress"
	"github.com/poteto/noodle/internal/workspaceartifacts"
	"github.com/poteto/noodle/skill"
	"github.com/poteto/noodle/worktree"
)

const LocalTaskCandidateRefusalPrefix = "local task candidate refused:"

type OpenShellRuntimeConfig struct {
	RuntimeDir, ContextID string
	Gateway               *OpenShellGateway
	Profile               OpenShellProfile
	SkillResolver         skill.Resolver
	EventSink             dispatcher.SessionEventSink
	MaxConcurrent         int
}

type OpenShellRuntime struct {
	config OpenShellRuntimeConfig
	mu     sync.Mutex
	active map[string]*openShellSession
}

func NewOpenShellRuntime(cfg OpenShellRuntimeConfig) (*OpenShellRuntime, error) {
	if cfg.Gateway == nil || cfg.ContextID == "" || !filepath.IsAbs(cfg.RuntimeDir) || cfg.MaxConcurrent < 0 {
		return nil, fmt.Errorf("openshell runtime owner/context/directory/concurrency invalid")
	}
	if cfg.Profile.ProgressSupervisor == "" || cfg.Profile.CLI == "" || cfg.Profile.PayloadDirectory == "" || len(cfg.Profile.Routes) == 0 {
		return nil, fmt.Errorf("openshell execution profile incomplete")
	}
	if err := os.MkdirAll(cfg.RuntimeDir, 0700); err != nil {
		return nil, err
	}
	canonical, err := filepath.EvalSymlinks(cfg.RuntimeDir)
	if err != nil {
		return nil, err
	}
	cfg.RuntimeDir = canonical
	cfg.Profile = freezeOpenShellProfile(cfg.Profile)
	return &OpenShellRuntime{config: cfg, active: make(map[string]*openShellSession)}, nil
}
func (r *OpenShellRuntime) CapacityAvailable() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.config.MaxConcurrent == 0 || len(r.active) < r.config.MaxConcurrent
}
func (r *OpenShellRuntime) Terminate(s SessionHandle) error { return s.Terminate() }
func (r *OpenShellRuntime) ForceKill(s SessionHandle) error { return s.ForceKill() }

// Local preparation fails before native submission. Once registered, the
// session owns every possible remote effect, including a lost Create response.
func (r *OpenShellRuntime) Dispatch(ctx context.Context, req DispatchRequest) (SessionHandle, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.config.MaxConcurrent > 0 && len(r.active) >= r.config.MaxConcurrent {
		return nil, fmt.Errorf("openshell concurrency limit reached")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	route, ok := r.config.Profile.Routes[req.Provider]
	if !ok || route.Spec == nil {
		return nil, fmt.Errorf("openshell harness %q not configured", req.Provider)
	}
	if req.Provider == "pi" && req.Model != "openrouter/deepseek/deepseek-v4.1-flash-1017" {
		return nil, fmt.Errorf("openshell Pi model differs from selected DeepSeek route")
	}
	if req.InstructionBundle != nil && r.config.Profile.InstructionVerifier == "" {
		return nil, fmt.Errorf("openshell instruction bundle has no configured guest verifier")
	}
	for key := range req.EnvVars {
		switch key {
		case "NOODLE_PROJECT_DIR", "NOODLE_ORDER_ID", "NOODLE_STAGE_INDEX":
		default:
			return nil, fmt.Errorf("openshell task environment override %q unsupported", key)
		}
	}
	if !req.AllowPrimaryCheckout {
		canonical, err := worktree.ValidateLinkedCheckout(req.WorktreePath)
		if err != nil {
			return nil, fmt.Errorf("openshell worktree enforcement: %w", err)
		}
		req.WorktreePath = canonical
	}
	if err := VerifyOpenShellProfile(r.config.Profile); err != nil {
		return nil, err
	}
	if err := workspaceartifacts.RequireClean(ctx, req.WorktreePath); err != nil {
		return nil, err
	}
	plan, err := dispatcher.PrepareRemoteHarness(r.config.RuntimeDir, r.config.SkillResolver, req, route.Binary, "/sandbox/noodle-sessions", r.config.Profile.InstructionVerifier)
	if err != nil {
		return nil, err
	}
	baseline, err := workspaceartifacts.Capture(ctx, req.WorktreePath, filepath.Join(plan.Directory, "repo"))
	if err != nil {
		return nil, err
	}
	proofs, err := workspaceartifacts.RebuildableDependencies(ctx, req.WorktreePath, baseline)
	if err != nil {
		return nil, err
	}
	archivePolicy := ""
	if len(proofs) != 0 {
		raw, err := json.Marshal(guestprogress.ArchivePolicy{Schema: 1, Dependencies: proofs})
		if err != nil {
			return nil, err
		}
		archivePolicy = string(raw)
		if _, err := guestprogress.ParseArchivePolicy(archivePolicy); err != nil {
			return nil, err
		}
	}
	order := req.EnvVars["NOODLE_ORDER_ID"]
	if order == "" {
		order = req.Name
	}
	attempt, err := openShellUUID()
	if err != nil {
		return nil, err
	}
	profileSHA, err := OpenShellDispatchSHA256(r.config.Profile)
	if err != nil {
		return nil, err
	}
	s := newOpenShellSession(r, plan.ID, plan.Directory)
	s.archivePolicy = archivePolicy
	s.receipt = openShellDispatchReceipt{Version: 1, ProfileSHA256: profileSHA, ContextID: r.config.ContextID, OrderID: order, AttemptID: attempt, SessionID: plan.ID, Target: req.WorktreePath, Baseline: baseline, Phase: "prepared", Outcome: SessionOutcome{Status: StatusFailed, Reason: "OpenShell attempt has not completed", ExitCode: -1}}
	if err := s.persist(); err != nil {
		return nil, err
	}
	r.active[s.id] = s
	go s.run(ctx, plan, req, route)
	return s, nil
}

type openShellDispatchReceipt struct {
	CredentialWaitError                                            string                       `json:",omitempty"`
	CredentialWaitReason                                           credentialWaitReason         `json:",omitempty"`
	CredentialSourceRecovery                                       *OpenShellSourceLaunchResult `json:",omitempty"`
	PublicationScratchError                                        string                       `json:",omitempty"`
	ProfileSHA256                                                  string
	CandidateHead                                                  string
	ProgressHead                                                   string
	Progress                                                       *guestprogress.Receipt
	ProgressSource                                                 *SessionReadbackFileRef
	Version                                                        int
	ContextID, OrderID, AttemptID, SessionID, Target, Phase, Error string
	Baseline                                                       *workspaceartifacts.Baseline
	Worker                                                         *OpenShellWorkerRecord
	Outcome                                                        SessionOutcome
	Delivery                                                       *workspaceartifacts.Result
	Maintenance                                                    *SessionReadbackFileRef
}

type openShellSession struct {
	archivePolicy         string
	owner                 *OpenShellRuntime
	id, dir               string
	mu                    sync.Mutex
	receipt               openShellDispatchReceipt
	custody               *OpenShellCustody
	worker                *OpenShellWorker
	model                 dispatcher.Session
	stopRequested         chan struct{}
	progressStopDone      chan struct{}
	progressStopRequestID string
	progressStopError     error
	stopOnce              sync.Once
	boundaryOnce          sync.Once
	boundaryDone          chan struct{}
	boundaryError         error
	done                  chan struct{}
	runExited             chan struct{}
}

func newOpenShellSession(r *OpenShellRuntime, id, dir string) *openShellSession {
	return &openShellSession{owner: r, id: id, dir: dir, stopRequested: make(chan struct{}), progressStopDone: make(chan struct{}), boundaryDone: make(chan struct{}), done: make(chan struct{}), runExited: make(chan struct{})}
}
func (s *openShellSession) ID() string            { return s.id }
func (s *openShellSession) Done() <-chan struct{} { return s.done }
func (s *openShellSession) Outcome() SessionOutcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.receipt.Outcome
}
func (s *openShellSession) TotalCost() float64 {
	s.mu.Lock()
	m := s.model
	s.mu.Unlock()
	if m != nil {
		return m.TotalCost()
	}
	return 0
}
func (s *openShellSession) VerdictPath() string {
	return filepath.Join(s.owner.config.RuntimeDir, "quality", s.id+".json")
}
func (s *openShellSession) Controller() AgentController { return NoopController() }
func (s *openShellSession) Terminate() error {
	s.stopOnce.Do(func() { close(s.stopRequested) })
	return nil
}
func (s *openShellSession) ForceKill() error { return s.Terminate() }
func (s *openShellSession) interrupted() bool {
	select {
	case <-s.stopRequested:
		return true
	default:
		return false
	}
}
func (s *openShellSession) persist() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.persistLocked()
}
func (s *openShellSession) persistLocked() error {
	if s.worker != nil {
		v := s.worker.Record()
		s.receipt.Worker = &v
	}
	b, e := json.Marshal(s.receipt)
	if e != nil {
		return e
	}
	return filex.WriteFileAtomicDurable(filepath.Join(s.dir, "openshell-dispatch.json"), b)
}
func (s *openShellSession) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.receipt.CredentialWaitReason = ""
	if s.receipt.Error == "" {
		s.receipt.Error = err.Error()
	} else {
		s.receipt.Error = errors.Join(errors.New(s.receipt.Error), err).Error()
	}
	s.receipt.Outcome = SessionOutcome{Status: StatusFailed, Reason: s.receipt.Error, ExitCode: -1}
	if e := s.persistLocked(); e != nil {
		s.receipt.Error = errors.Join(err, e).Error()
		s.receipt.Outcome.Reason = s.receipt.Error
	}
}
func (s *openShellSession) complete() {
	s.owner.mu.Lock()
	removed := s.removeActiveLocked()
	s.owner.mu.Unlock()
	if removed {
		close(s.done)
	}
}

// The caller that removes the registered handle publishes Done after releasing
// its owner locks, so completion observers can immediately attempt readback.
func (s *openShellSession) removeActiveLocked() bool {
	if s.owner.active[s.id] != s {
		return false
	}
	delete(s.owner.active, s.id)
	return true
}
func (s *openShellSession) phase(phase string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.receipt.Phase = phase
	return s.persistLocked()
}

func (s *openShellSession) run(ctx context.Context, plan *dispatcher.RemoteHarness, req DispatchRequest, route OpenShellRoute) {
	// A retained dispatch may stay active after the actual execution returns.
	// A reconstructed handle has no corresponding run-exit observation.
	defer close(s.runExited)
	// Cancellation requests the original VM stop. It never substitutes a local
	// stream cancellation for proof that the remote worker stopped.
	go func() {
		select {
		case <-ctx.Done():
			_ = s.Terminate()
		case <-s.done:
		}
	}()
	if ctx.Err() != nil || s.interrupted() {
		s.fail(fmt.Errorf("openshell dispatch cancelled before submission"))
		s.complete()
		return
	}
	custody, err := s.owner.config.Gateway.AcquireForDispatch(ctx, s.owner.config.ContextID)
	if err != nil {
		s.fail(err)
		s.complete()
		return
	}
	s.custody = custody
	releaseCredentials, err := s.waitCredentials(ctx, route.Spec.Providers)
	if err != nil {
		s.fail(err)
		if s.interrupted() || errors.Is(err, context.Canceled) {
			s.mu.Lock()
			s.receipt.Outcome.Status = StatusCancelled
			if persistErr := s.persistLocked(); persistErr != nil {
				s.receipt.Error = errors.Join(err, persistErr).Error()
				s.receipt.Outcome.Reason = s.receipt.Error
			}
			s.mu.Unlock()
		}
		s.complete()
		return
	}
	go func() { <-s.done; releaseCredentials() }()
	if err = s.phase("creating"); err != nil {
		s.fail(err)
		s.complete()
		return
	}
	op, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	name, err := custody.Create(op, OpenShellTask{OrderID: s.receipt.OrderID, AttemptID: s.receipt.AttemptID, SessionID: s.id}, route.Spec)
	cancel()
	if err != nil {
		s.fail(err)
		if name == "" {
			s.complete()
		}
		return
	}
	var identity OpenShellIdentity
	for _, record := range custody.Snapshot().Records {
		if record.Name == name {
			identity = record.Worker.Identity
			break
		}
	}
	worker, err := NewOpenShellWorker(identity)
	if err != nil {
		s.fail(err)
		return
	}
	s.mu.Lock()
	s.worker = worker
	s.mu.Unlock()
	if err = s.phase("provisioning"); err == nil {
		err = s.waitReady()
	}
	if err == nil && !s.interrupted() {
		err = s.transfer("upload", plan.Directory+string(filepath.Separator)+"repo", "/sandbox")
	}
	if err == nil && !s.interrupted() {
		err = VerifyOpenShellProfile(s.owner.config.Profile)
	}
	if err == nil && !s.interrupted() {
		err = s.transfer("upload", s.owner.config.Profile.PayloadDirectory, "/sandbox")
	}
	if err == nil && !s.interrupted() {
		err = s.uploadInstructions(plan)
	}
	if err == nil && !s.interrupted() {
		err = s.waitProviders(route.Spec.GetProviders())
	}
	if err == nil && !s.interrupted() {
		err = s.phase("executing")
	}
	if err != nil || s.interrupted() {
		if err == nil {
			err = fmt.Errorf("openshell dispatch stopped before model launch")
		}
		s.fail(err)
		s.finishStopped()
		return
	}
	requestID, err := openShellUUID()
	if err != nil {
		s.fail(err)
		s.finishStopped()
		return
	}
	env := map[string]string{"NOODLE_PROJECT_DIR": "/sandbox/repo", "NOODLE_ORDER_ID": s.receipt.OrderID, "NOODLE_STAGE_INDEX": req.EnvVars["NOODLE_STAGE_INDEX"], "NOODLE_SESSION_DIR": plan.GuestSessionDir}
	execCtx, cancelExec := context.WithCancel(context.Background())
	defer cancelExec()
	token, err := progressToken()
	if err != nil {
		s.fail(err)
		s.finishStopped()
		return
	}
	command, err := wrapOpenShellProgressWithPolicy(OpenShellCommand{RequestID: requestID, Argv: plan.Command(), Workdir: "/sandbox/repo", Env: env}, s.owner.config.Profile.ProgressSupervisor, s.id, token, progressDirectory(s.id), s.archivePolicy)
	if err != nil {
		s.fail(err)
		s.finishStopped()
		return
	}
	if s.interrupted() {
		s.fail(fmt.Errorf("openshell stopped before supervisor launch"))
		s.finishStopped()
		return
	}
	owned, launchErr := custody.StartOwned(execCtx, identity.Sandbox, s.receipt.AttemptID, command)
	if owned == nil {
		s.fail(launchErr)
		return
	}
	process := newOpenShellHarnessProcess(owned, s.Terminate)
	go s.watchProgressStop(process.Done())
	model, err := plan.Start(context.Background(), process, s.owner.config.EventSink)
	if err != nil {
		s.fail(err)
		_ = s.Terminate()
		return
	}
	s.mu.Lock()
	s.model = model
	s.mu.Unlock()
	if launchErr != nil {
		s.fail(launchErr)
		_ = s.Terminate()
	}
	<-model.Done()
	<-s.progressStopDone
	if s.progressStopError != nil {
		s.retainProgress(s.progressStopError)
		return
	}
	result := process.result()
	worker.RecordExecResult(result)
	outcome := model.Outcome()
	worker.RecordModelOutcome(outcome)
	s.mu.Lock()
	s.receipt.Outcome = outcome
	s.mu.Unlock()
	if launchErr != nil || !result.ExitObserved || result.ExitCode != 0 || result.InputError != "" || result.StreamError != "" {
		s.retainProgress(fmt.Errorf("openshell native supervisor execution incomplete: %s; input=%s; stream=%s", result.Reason, result.InputError, result.StreamError))
		return
	}
	if err = s.phase("returning"); err != nil {
		s.fail(err)
		return
	}
	// Native SSH cannot connect after VM Stopped. Download into evidence first;
	// apply only after the original VM is conclusively stopped.
	if err = s.receiveProgress(command); err != nil {
		s.retainProgress(err)
		return
	}
	s.mu.Lock()
	outcome.ExitCode = s.receipt.Progress.ExitCode
	if s.interrupted() {
		outcome.Status = StatusCancelled
		outcome.Reason = "OpenShell interrupted; guest progress saved"
	} else if outcome.ExitCode != 0 {
		outcome.Status = StatusFailed
		outcome.Reason = "OpenShell harness exited unsuccessfully; guest progress saved"
	}
	s.receipt.Outcome = outcome
	s.mu.Unlock()
	worker.RecordModelOutcome(outcome)
	s.stopBoundary()
	if s.boundaryError != nil {
		s.fail(s.boundaryError)
		return
	}
	if err == nil {
		if err = s.phase("delivery-in-progress"); err != nil {
			s.fail(err)
			return
		}
		delivery, applyErr := workspaceartifacts.Apply(context.Background(), req.WorktreePath, s.receipt.Baseline, filepath.Join(s.dir, "returned"), filepath.Join(s.dir, "delivery"))
		s.mu.Lock()
		s.receipt.Delivery = delivery
		s.mu.Unlock()
		if applyErr != nil {
			s.fail(applyErr)
			if delivery != nil && delivery.State == "unknown" {
				_ = s.phase("delivery-unknown")
				return
			}
		}
		if applyErr == nil && (delivery.Applied || delivery.State == "unchanged") {
			if err = s.phase("publishing"); err != nil {
				s.fail(err)
				return
			}
			message := fmt.Sprintf("feat: retain OpenShell worker output\n\nRecord the validated result for order %s from native session %s after its original VM stopped. The candidate remains subject to the existing review process.", s.receipt.OrderID, s.id)
			scope := req.LocalTaskScope
			if s.Outcome().Status != StatusCompleted || s.interrupted() {
				message = fmt.Sprintf("chore: preserve interrupted OpenShell progress\n\nSave the validated workspace for order %s from native session %s after its original VM stopped. This progress version is not a completed or accepted candidate.", s.receipt.OrderID, s.id)
				scope = nil
			}
			refusedMessage := fmt.Sprintf("chore: preserve refused OpenShell candidate as progress\n\nRetain order %s from native session %s for original-owner inspection after it failed the admitted candidate contract.", s.receipt.OrderID, s.id)
			candidate, publishErr := workspaceartifacts.PublishLocalTask(context.Background(), req.WorktreePath, s.receipt.Baseline, delivery, message, scope, refusedMessage)
			if publishErr != nil {
				s.fail(publishErr)
				return
			} else {
				s.mu.Lock()
				if delivery.LocalTaskRefused() {
					s.receipt.Outcome.Status = StatusFailed
					s.receipt.Outcome.HasDeliverable = false
					reason := LocalTaskCandidateRefusalPrefix
					for _, finding := range []struct {
						field string
						paths []string
					}{{"write_paths", delivery.ScopeViolations}, {"task_role.write_paths", delivery.RoleScopeViolations}, {"files.type", delivery.UnsupportedPaths}, {"files.path", delivery.InvalidPaths}} {
						if len(finding.paths) != 0 {
							reason += fmt.Sprintf(" %s=%q", finding.field, finding.paths)
						}
					}
					s.receipt.Outcome.Reason = reason
				}
				if s.receipt.Outcome.Status == StatusCompleted && !s.interrupted() {
					s.receipt.CandidateHead = candidate
				} else {
					s.receipt.ProgressHead = candidate
					if s.interrupted() {
						s.receipt.Outcome.Status = StatusCancelled
						s.receipt.Outcome.Reason = "OpenShell interrupted; guest progress saved"
					}
				}
				s.mu.Unlock()
			}
		}
	}
	if s.receipt.Delivery == nil || !s.receipt.Delivery.LocalTaskRefused() {
		worker.RecordModelOutcome(s.Outcome())
	}
	if s.Outcome().Status == StatusCompleted && !s.interrupted() && s.receipt.Delivery != nil {
		if err = workspaceartifacts.ReleasePublicationScratch(context.Background(), req.WorktreePath, s.receipt.Baseline, s.receipt.Delivery, s.receipt.CandidateHead); err != nil {
			if !errors.Is(err, workspaceartifacts.ErrPublicationScratchHeld) {
				s.fail(err)
				return
			}
			// Publication is already durable. Preserve a refused scratch cleanup
			// separately; it cannot invalidate the task or strand a settled handle.
			s.mu.Lock()
			s.receipt.PublicationScratchError = err.Error()
			s.mu.Unlock()
		}
	}
	if err = s.phase("settled"); err != nil {
		s.fail(err)
		return
	}
	s.complete()
}

func (s *openShellSession) waitReady() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		if s.interrupted() {
			return fmt.Errorf("openshell provisioning interrupted")
		}
		if err := s.worker.Readback(ctx, s.custody); err != nil {
			return err
		}
		if s.worker.Record().Boundary == OpenShellBoundaryReady {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("openshell VM readiness: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}
func (s *openShellSession) finishStopped() {
	s.stopBoundary()
	if s.boundaryError != nil {
		s.fail(s.boundaryError)
		return
	}
	if err := s.phase("settled"); err != nil {
		s.fail(err)
		return
	}
	s.complete()
}
func (s *openShellSession) stopBoundary() {
	s.boundaryOnce.Do(func() {
		defer close(s.boundaryDone)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		err := s.worker.Stop(ctx, s.custody, s.custody)
		for err == nil && s.worker.Record().Boundary != OpenShellBoundaryStopped {
			select {
			case <-ctx.Done():
				err = ctx.Err()
			case <-time.After(250 * time.Millisecond):
				err = s.worker.Readback(ctx, s.custody)
			}
		}
		s.boundaryError = err
		if p := s.persist(); p != nil {
			s.boundaryError = errors.Join(err, p)
		}
	})
	<-s.boundaryDone
}

func (r *OpenShellRuntime) Recover(ctx context.Context) ([]RecoveredSession, error) {
	paths, err := filepath.Glob(filepath.Join(r.config.RuntimeDir, "sessions", "*", "openshell-dispatch.json"))
	if err != nil {
		return nil, err
	}
	unresolved := paths[:0]
	for _, path := range paths {
		disposition, err := r.archiveRecoveryRetiredAtStartup(path)
		if err != nil {
			return nil, err
		}
		if disposition == nil {
			unresolved = append(unresolved, path)
		}
	}
	paths = unresolved
	if len(paths) == 0 {
		return nil, nil
	}
	custody, err := r.config.Gateway.Acquire(ctx, r.config.ContextID)
	if err != nil {
		return nil, err
	}
	var recovered []RecoveredSession
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var receipt openShellDispatchReceipt
		if err = json.Unmarshal(raw, &receipt); err != nil {
			return nil, err
		}
		if receipt.Version != 1 {
			return nil, fmt.Errorf("openshell saved dispatch version unsupported")
		}
		if receipt.Phase == "settled" {
			if receipt.Maintenance != nil {
				binding, err := maintainedRecoveryBinding(filepath.Dir(path))
				if err != nil {
					return nil, err
				}
				if binding == nil {
					return nil, fmt.Errorf("maintained native recovery binding disappeared")
				}
				observed, err := r.ReadMaintainedProgress(ctx, *binding)
				if err != nil || !observed {
					return nil, errors.Join(err, fmt.Errorf("maintained native recovery requires fresh stopped readback"))
				}
			}
			continue
		}
		if receipt.ContextID != r.config.ContextID {
			return nil, fmt.Errorf("openshell saved dispatch binding conflicts with context")
		}
		s := newOpenShellSession(r, receipt.SessionID, filepath.Dir(path))
		s.receipt = receipt
		s.custody = custody
		var original *OpenShellCustodyRecord
		for _, v := range custody.Snapshot().Records {
			if v.Task.SessionID == s.id && v.Task.AttemptID == receipt.AttemptID && v.Task.OrderID == receipt.OrderID {
				copy := v
				original = &copy
				break
			}
		}
		r.mu.Lock()
		r.active[s.id] = s
		r.mu.Unlock()
		if original == nil {
			s.fail(fmt.Errorf("interrupted before native create; explicit new attempt required"))
			s.complete()
		} else if original.CreateAcknowledged {
			w, readErr := custody.RecoverWorker(ctx, original.Worker.Identity.Sandbox)
			s.worker = w
			s.fail(errors.Join(fmt.Errorf("interrupted attempt retained at %s; inspect original VM and local delivery evidence before an explicit new attempt; no operation replayed", receipt.Phase), readErr))
			if w != nil && readErr == nil && original.Exec == nil && w.Record().Boundary == OpenShellBoundaryStopped && !openShellDeliveryPending(receipt.Phase) {
				s.complete()
			} else if w != nil && original.Exec == nil && !openShellDeliveryPending(receipt.Phase) {
				go func() {
					select {
					case <-s.stopRequested:
						s.finishStopped()
					case <-s.done:
					}
				}()
			}
		} else {
			s.fail(fmt.Errorf("original native create acknowledgement unresolved"))
		}
		recovered = append(recovered, RecoveredSession{OrderID: receipt.OrderID, SessionHandle: s, RuntimeName: "openshell", Reason: s.Outcome().Reason})
	}
	return recovered, nil
}

func openShellDeliveryPending(phase string) bool {
	return phase == "progress-unknown" || phase == "delivery-in-progress" || phase == "delivery-unknown" || phase == "publishing"
}

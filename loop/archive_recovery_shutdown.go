package loop

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/poteto/noodle/internal/admission"
	loopruntime "github.com/poteto/noodle/runtime"
)

type archiveRecoveryShutdown struct {
	disposition loopruntime.SessionReadbackFileRef
	confirmed   chan struct{}
}

// HoldArchiveRecoveryShutdown asks the original actor to retain only the
// current paused attempt. The Host checks the captured source against the
// original request and shutdown boundary before allowing its reclaim call.
func (l *Loop) HoldArchiveRecoveryShutdown(ctx context.Context) (loopruntime.SessionReadbackFileRef, func(), error) {
	hold := &archiveRecoveryShutdown{confirmed: make(chan struct{})}
	request := releaseRequest{ctx: ctx, reply: make(chan error, 1), archiveShutdown: hold}
	select {
	case l.releaseRequests <- request:
	case <-l.runDone:
		return loopruntime.SessionReadbackFileRef{}, nil, ErrReleaseBusy
	case <-ctx.Done():
		return loopruntime.SessionReadbackFileRef{}, nil, ctx.Err()
	}
	select {
	case err := <-request.reply:
		if err != nil {
			return loopruntime.SessionReadbackFileRef{}, nil, err
		}
		return hold.disposition, func() { close(hold.confirmed) }, nil
	case <-ctx.Done():
		return loopruntime.SessionReadbackFileRef{}, nil, ctx.Err()
	}
}

func (l *Loop) archiveRecoveryShutdownCandidate() (loopruntime.SessionReadbackFileRef, error) {
	var empty loopruntime.SessionReadbackFileRef
	if l.state != StatePaused || !l.deps.CleanupCompleted || l.deps.Admission == nil ||
		l.resourceUnknown != nil || l.deps.CheckoutArchivePolicy == nil ||
		len(l.config.Runtime.AdmittedOrders) != 1 {
		return empty, ErrReleaseBusy
	}
	order := l.canonical.Orders[l.config.Runtime.AdmittedOrders[0]]
	if len(order.Stages) != 1 {
		return empty, ErrReleaseBusy
	}
	stage := order.Stages[0]
	if !l.isAdmittedLocalTask(order, stage) || stage.Runtime != "openshell" || len(stage.Attempts) == 0 {
		return empty, ErrReleaseBusy
	}
	attempt := stage.Attempts[len(stage.Attempts)-1]
	if !cleanupSessionName(attempt.SessionID) {
		return empty, ErrReleaseBusy
	}
	var disposition struct {
		Lease admission.MachineSessionLease `json:"lease"`
	}
	ref, err := loopruntime.ReadSessionReadbackFile(filepath.Join(l.runtimeDir, "sessions", attempt.SessionID, "archive-recovery-cleanup-disposition.json"), &disposition)
	if err != nil {
		return empty, err
	}
	bound := disposition.Lease.Binding
	if bound == nil || bound.ContextID != l.deps.AdmissionContext || bound.OrderID != order.OrderID ||
		bound.AttemptID != attempt.AttemptID || bound.SessionID != attempt.SessionID || bound.StageIndex != stage.StageIndex ||
		bound.RetryCount != len(stage.Attempts)-1 || bound.Runtime != stage.Runtime {
		return empty, ErrReleaseBusy
	}
	if err := archiveRecoveryLocalCheckoutPolicy(*l.deps.CheckoutArchivePolicy); err != nil {
		return empty, err
	}
	return ref, nil
}

// Once selected, this actor stops processing control files and cycles. It only
// accepts its original archive reclamation once, then finishes the same context.
func (l *Loop) runArchiveRecoveryShutdown(ctx context.Context, disposition loopruntime.SessionReadbackFileRef, ticks <-chan time.Time) error {
	settled := l.cleanupSettledLocalArchive(&disposition, false) == nil
	attempted := settled
	finalizationUnknown := false
	finish := func() bool {
		if !settled {
			return false
		}
		err := l.drainCompletions(ctx)
		if err == nil {
			err = l.cleanupSettledLocalArchive(&disposition, true)
		}
		if err == nil {
			l.terminalCause = TerminalAutoCompleted
			return true
		}
		if !errors.Is(err, ErrReleaseBusy) {
			settled = false
			finalizationUnknown = true
			l.logger.Error("archive shutdown completion requires original readback", "error", err)
		}
		return false
	}
	if finish() {
		return nil
	}
	for {
		var request releaseRequest
		var err error
		select {
		case <-ctx.Done():
			return nil
		case request = <-l.releaseRequests:
			if attempted || request.archiveRecovery == nil || request.archiveRecovery.input.Disposition != disposition ||
				!request.archiveRecovery.input.LocalBranch || request.ctx.Err() != nil {
				request.reply <- ErrReleaseBusy
				continue
			}
			attempted = true
			recovery := request.archiveRecovery
			recovery.result, err = l.reclaimArchiveRecovery(request.ctx, recovery.input)
			settled = err == nil && recovery.result.Status == "archive_recovery_reclaimed"
		case <-ticks:
			if attempted && !settled && !finalizationUnknown {
				settled = l.cleanupSettledLocalArchive(&disposition, false) == nil
			}
		}
		finished := finish()
		if request.reply != nil {
			request.reply <- err
		}
		if finished {
			return nil
		}
	}
}

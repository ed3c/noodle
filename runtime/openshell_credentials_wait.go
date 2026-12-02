package runtime

import (
	"context"
	"errors"
	"time"
)

const openShellCredentialReadbackTimeout = 10 * time.Second

func (o *OpenShellGateway) recoverCredentialSource(ctx context.Context, source OpenShellCredentialSource) (OpenShellSourceLaunchResult, error) {
	if o.credentialSourceRecovery != nil {
		return o.credentialSourceRecovery(ctx, source)
	}
	return RecoverOpenShellSource(ctx, source, true)
}

func retrySourceLaunchReadback(result OpenShellSourceLaunchResult, err error) bool {
	if err != nil || len(result.Effects) != 0 {
		return false
	}
	switch result.Requires {
	case "source_launch_lock", "source_agent_readiness":
		return result.Status == "blocked"
	case "source_socket_readback", "authenticated_source_readback":
		return result.Status == "unknown"
	}
	return false
}

// Waiting stays in the original pre-Create session. Each observation is bounded;
// an uncertain effect still uses its persisted source readback/native request ID.
func (s *openShellSession) waitCredentials(ctx context.Context, providers []string) (func(), error) {
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-s.stopRequested:
			cancel()
		case <-waitCtx.Done():
		}
	}()
	backoff := 500 * time.Millisecond // same initial observation interval as provider readiness
	recoveryChecksLeft := 3
	gateway := s.owner.config.Gateway
	source := gateway.spec.CredentialSource
	if gateway.credentialTLS != nil {
		// The Source auth maintenance flow owns any change to the frozen transport.
		source = nil
	}
	for {
		if err := waitCtx.Err(); err != nil {
			return nil, err
		}
		op, stop := context.WithTimeout(waitCtx, openShellCredentialReadbackTimeout)
		release, err := gateway.EnsureCredentials(op, providers)
		stop()
		if err == nil {
			if waitCtx.Err() != nil {
				release()
				return nil, waitCtx.Err()
			}
			var effects []string
			if source != nil {
				reconcile := gateway.credentialSourceReconcile
				if reconcile == nil {
					reconcile = reconcileOpenShellSourceLaunch
				}
				effects = reconcile(waitCtx, *source)
			}
			s.mu.Lock()
			if recovery := s.receipt.CredentialSourceRecovery; recovery != nil {
				recovery.Effects = append(recovery.Effects, effects...)
			}
			if s.receipt.Phase == "credential_waiting" {
				s.receipt.Error = ""
				s.receipt.CredentialWaitReason = ""
			}
			persistErr := s.persistLocked()
			s.mu.Unlock()
			stopErr := waitCtx.Err()
			if s.interrupted() {
				stopErr = context.Canceled
			}
			if stopErr != nil {
				release()
				return nil, errors.Join(stopErr, persistErr)
			}
			if persistErr != nil {
				release()
				return nil, persistErr
			}
			return release, nil
		}
		if waitCtx.Err() != nil {
			return nil, waitCtx.Err()
		}
		var waiting *openShellCredentialWaiting
		if !errors.As(err, &waiting) {
			return nil, err
		}
		s.mu.Lock()
		s.receipt.Phase, s.receipt.Error, s.receipt.CredentialWaitError = "credential_waiting", err.Error(), err.Error()
		s.receipt.CredentialWaitReason = waiting.reason
		persistErr := s.persistLocked()
		s.mu.Unlock()
		if persistErr != nil {
			return nil, persistErr
		}
		select {
		case <-s.stopRequested:
			return nil, context.Canceled
		case <-waitCtx.Done():
			return nil, waitCtx.Err()
		default:
		}
		if recoveryChecksLeft > 0 && waiting.reason == credentialSourceUnavailable && source != nil {
			recoveryChecksLeft--
			recoveryCtx, finishRecovery := context.WithTimeout(waitCtx, 5*time.Second)
			result, recoveryErr := gateway.recoverCredentialSource(recoveryCtx, *source)
			finishRecovery()
			if recoveryErr != nil && result.Status == "" {
				result.Status = "unknown"
			}
			// Temporary, side-effect-free observations can change on the next probe.
			// Actual or indeterminate launch effects stay with the Source owner.
			if !retrySourceLaunchReadback(result, recoveryErr) {
				recoveryChecksLeft = 0
			}
			s.mu.Lock()
			s.receipt.CredentialSourceRecovery = &result
			err := s.persistLocked()
			s.mu.Unlock()
			if err != nil {
				return nil, err
			}
		}
		timer := time.NewTimer(backoff)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return nil, waitCtx.Err()
		case <-timer.C:
		}
		if backoff < 5*time.Second {
			backoff = min(backoff*2, 5*time.Second)
		}
	}
}

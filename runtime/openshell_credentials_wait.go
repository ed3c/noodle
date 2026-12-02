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
	recoveryObserved := false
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
				effects = reconcileOpenShellSourceLaunch(waitCtx, *source)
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
		if !recoveryObserved && waiting.reason == credentialSourceUnavailable && source != nil {
			recoveryObserved = true
			recoveryCtx, finishRecovery := context.WithTimeout(waitCtx, 5*time.Second)
			result, recoveryErr := gateway.recoverCredentialSource(recoveryCtx, *source)
			finishRecovery()
			if recoveryErr != nil && result.Status == "" {
				result.Status = "unknown"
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

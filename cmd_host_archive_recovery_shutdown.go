package main

import (
	"context"
	"path/filepath"
	"time"

	loopruntime "github.com/poteto/noodle/runtime"
)

type hostArchiveRecoveryShutdownHolder interface {
	HoldArchiveRecoveryShutdown(context.Context) (loopruntime.SessionReadbackFileRef, func(), error)
}

func (h *noodleHost) holdShutdownArchive(ctx context.Context, c *hostContext, before time.Time) (hostRequest, bool) {
	holder, ok := c.runtime.(hostArchiveRecoveryShutdownHolder)
	if before.IsZero() || !ok || !c.openShell || !c.receipt.CleanupCompleted || c.done == nil || c.failed {
		return hostRequest{}, false
	}
	hold, err := archiveRecoveryPaused(filepath.Join(c.receipt.ProjectDir, ".noodle"))
	if err != nil {
		return hostRequest{}, false
	}
	snapshotCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	ref, confirm, err := holder.HoldArchiveRecoveryShutdown(snapshotCtx)
	if err != nil || confirm == nil {
		return hostRequest{}, false
	}
	d, original, err := readOriginalArchiveRecoveryDisposition(ref)
	if err != nil || d.Hold != hold || d.ContextID != c.receipt.ContextID || d.HostInstanceID != h.instanceID ||
		original.ProjectDir != c.receipt.ProjectDir || !archiveShutdownSourceBefore(ref, before) ||
		!archiveShutdownSourceBefore(d.LandingProof, before) {
		return hostRequest{}, false
	}
	local, err := isArchiveRecoveryLocalBranch(d.LandingProof)
	if err != nil || !local {
		return hostRequest{}, false
	}
	bound, err := originalHostTaskClient(original.ProjectDir, d.Request.Path, d.OrderID, d.SessionID, archiveRecoveryReclaimRequest)
	if err != nil {
		return hostRequest{}, false
	}
	req := bound.Request
	req.ArchiveRecoveryDisposition = &ref
	owner, _, err := h.originalTaskContext(req)
	if err != nil || owner != c {
		return hostRequest{}, false
	}
	confirm()
	return req, true
}

func (h *noodleHost) matchesShutdownArchive(held, req hostRequest) bool {
	return req.InstanceID == held.InstanceID && req.BinarySHA256 == held.BinarySHA256 &&
		req.AdmissionSHA == held.AdmissionSHA && req.RequestID == held.RequestID &&
		req.ReadbackRequest == held.ReadbackRequest && req.ReadbackOrderID == held.ReadbackOrderID &&
		req.ReadbackSessionID == held.ReadbackSessionID &&
		req.ArchiveRecoveryDisposition != nil && held.ArchiveRecoveryDisposition != nil &&
		*req.ArchiveRecoveryDisposition == *held.ArchiveRecoveryDisposition &&
		h.contexts[req.ContextID] != nil && hostReceiptMatches(req, h.contexts[req.ContextID].receipt)
}

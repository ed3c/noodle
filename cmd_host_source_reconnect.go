package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"time"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/procx"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/spf13/cobra"
)

type sourceReconnectStatus struct {
	Schema    int      `json:"schema"`
	Owner     string   `json:"owner"`
	Status    string   `json:"status"`
	Instance  string   `json:"host_instance_id,omitempty"`
	Gateway   string   `json:"gateway,omitempty"`
	Workspace string   `json:"workspace,omitempty"`
	Quota     string   `json:"current_quota,omitempty"`
	Requires  []string `json:"requires,omitempty"`
	Effects   []string `json:"effects"`
}

func newHostSourceReconnectCmd() *cobra.Command {
	var planPath, expected, launchAgent, profile string
	var registeredSource, apply bool
	cmd := &cobra.Command{
		Use:   "source-reconnect",
		Short: "Inspect or recover the original OpenShell credential source",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var result any
			var err error
			switch {
			case registeredSource || cmd.Flags().Changed("register-launch-agent"):
				if cmd.Flags().Changed("plan") || cmd.Flags().Changed("expected-source-instance") {
					return errors.New("registered credential source and original generation readback are separate modes")
				}
				if cmd.Flags().Changed("register-launch-agent") && (apply || !filepath.IsAbs(launchAgent)) {
					return errors.New("registration requires an absolute LaunchAgent path and cannot use --apply")
				}
				result, err = reconnectRegisteredSource(cmd.Context(), profile, launchAgent, apply)
			case cmd.Flags().Changed("profile") || cmd.Flags().Changed("apply"):
				return errors.New("--profile and --apply require the registered credential source mode")
			default:
				result, err = observeSourceReconnect(cmd.Context(), planPath, expected)
			}
			if encodeErr := json.NewEncoder(cmd.OutOrStdout()).Encode(result); encodeErr != nil {
				return encodeErr
			}
			return err
		},
	}
	cmd.Flags().StringVar(&planPath, "plan", "", "Original Source service maintenance plan")
	cmd.Flags().StringVar(&expected, "expected-source-instance", "", "Exact currently selected Source service generation")
	cmd.Flags().BoolVar(&registeredSource, "registered-source", false, "Inspect the original credential source selected by the Goal Host profile")
	cmd.Flags().BoolVar(&apply, "apply", false, "Start the exact registered user service if the original endpoint is down")
	cmd.Flags().StringVar(&launchAgent, "register-launch-agent", "", "Register an existing user LaunchAgent once for automatic recovery")
	cmd.Flags().StringVar(&profile, "profile", "", "Absolute Goal Host profile path (defaults to the installed template)")
	return cmd
}

func reconnectRegisteredSource(ctx context.Context, profile, launchAgent string, apply bool) (loopruntime.OpenShellSourceLaunchResult, error) {
	var result loopruntime.OpenShellSourceLaunchResult
	if profile != "" && !filepath.IsAbs(profile) {
		return result, errors.New("Goal Host profile path must be absolute")
	}
	ref, loaded, err := readGoalHostTemplate(profile)
	if err != nil {
		return result, err
	}
	if err := loopruntime.VerifySessionReadbackFiles(map[string]loopruntime.SessionReadbackFileRef{"profile": ref}); err != nil {
		return result, err
	}
	if err := loopruntime.VerifyOpenShellProfile(loaded); err != nil {
		return result, err
	}
	source := loaded.CredentialOrigin
	if source.BindingSHA256 == "" {
		return result, errors.New("Goal Host profile has no original OpenShell credential source")
	}
	if launchAgent != "" {
		return loopruntime.RegisterOpenShellSourceLaunch(ctx, source, launchAgent)
	}
	return loopruntime.RecoverOpenShellSource(ctx, source, apply)
}

func observeSourceReconnect(ctx context.Context, planPath, expected string) (sourceReconnectStatus, error) {
	result := sourceReconnectStatus{Schema: 1, Owner: "Noodle.SourceService", Status: "unknown", Effects: []string{}}
	if !filepath.IsAbs(planPath) || !validPoolID(expected) {
		return result, errors.New("absolute original Source plan and exact generation required")
	}
	var p hostMaintenancePlan
	if _, err := loopruntime.ReadSessionReadbackFile(planPath, &p); err != nil {
		return result, err
	}
	root, err := existingHostDirectory()
	if err != nil || p.Root != root || p.SourcePolicy == nil ||
		(p.SourcePolicy.Operation != "operator-service-restore" && p.SourcePolicy.Operation != "operator-service-upgrade") {
		return result, errors.New("the confirmed Source service plan and original Host root are required")
	}
	if err = validateSourcePolicyPlan(p, verifySourceReconnectFiles); err != nil {
		if os.IsNotExist(err) {
			result.Status = "blocked"
			result.Requires = []string{"original_source_plan_inputs"}
		}
		return result, err
	}
	dir := filepath.Join(root, "maintenance", p.PlanSHA)
	var j restrictedMaintenance
	_, err = loopruntime.ReadSessionReadbackFile(filepath.Join(dir, "journal.json"), &j)
	if err != nil || j.Schema != 1 || j.Phase != "source-service-active" || len(j.Tasks) != 0 || !reflect.DeepEqual(j.Plan, p) {
		return result, errors.New("original Source service journal has no active deployment readback")
	}
	var retired restrictedMaintenance
	proof, err := loopruntime.ReadSessionReadbackFile(filepath.Join(dir, "source-retired-phase.json"), &retired)
	if err != nil || !reflect.DeepEqual(retired.Plan, p) {
		return result, errors.New("original Source retired phase does not bind the selected plan")
	}
	pool, err := readHostPool(root)
	if err != nil {
		return result, err
	}
	selected := pool.Generations[expected]
	if pool.Active != expected || selected.SourceService == nil || *selected.SourceService != proof ||
		selected.ID != expected || selected.Process.SessionID != selected.ID || selected.Process.StartedAt.IsZero() ||
		selected.Binary != p.Target || selected.SHA != p.TargetSHA {
		return result, errors.New("original Source service selection changed")
	}
	if err = sourceServicePoolHeld(pool, p, verifySourceReconnectFiles); err != nil {
		return result, err
	}
	op, err := readSourcePolicySnapshot(p.SourcePolicy.Snapshot)
	if err != nil {
		return result, err
	}
	if op.OperatorPolicy == nil {
		return result, errors.New("original Source operator policy is unavailable")
	}
	bound, err := loopruntime.LoadOpenShellGatewaySpec(op.OperatorPolicy.After.Path)
	if err != nil || bound.Binding != op.OperatorPolicy.AfterBinding || bound.CredentialSource != nil {
		return result, errors.New("original Source service profile differs")
	}
	if err = loopruntime.VerifySessionReadbackFiles(map[string]loopruntime.SessionReadbackFileRef{"profile": op.OperatorPolicy.After}); err != nil {
		return result, err
	}
	result.Instance, result.Gateway, result.Workspace = expected, bound.Binding.Gateway, bound.Binding.Workspace
	// The original service checks its own process, OpenShell operator connection and
	// driver before reporting healthy. A socket or an old journal cannot replace it.
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	raw, rpcErr := nativeHostRPC(probeCtx, selected.Directory, hostRequest{Operation: "source_service_readback"})
	cancel()
	if rpcErr == nil {
		var health struct {
			Status   string `json:"status"`
			Instance string `json:"host_instance_id"`
			Binary   string `json:"binary_sha256"`
			PID      int    `json:"host_pid"`
		}
		if json.Unmarshal(raw, &health) == nil && health.Status == "healthy" && health.Instance == selected.ID &&
			health.Binary == selected.SHA && health.PID == selected.Process.PID {
			result.Status = "ready"
			return result, nil
		}
		return result, errors.New("original Source service is reachable but its health is unresolved")
	}
	if err = verifySourceServiceRetirement(retired, verifySourceReconnectFiles); err != nil {
		return result, err
	}
	var records map[string]admission.Resident
	if _, err = loopruntime.ReadSessionReadbackFile(filepath.Join(selected.Directory, "residents.json"), &records); err != nil {
		return result, err
	}
	resident := records[bound.Resident.Name]
	guard, err := loopruntime.OpenShellGatewayGuardID(bound)
	if err != nil || len(records) != 1 || resident.Name != bound.Resident.Name || resident.GuardID != guard {
		return result, errors.New("original Source service resident identity is missing or changed")
	}
	if err = verifyColdSourceAbsence(selected, resident, procx.ProcessGroupAbsent, func() error {
		return observeColdSourceDeployment(ctx, bound)
	}); err != nil {
		return result, err
	}
	result.Status = "blocked"
	result.Requires = []string{"original_source_resident_preparation", "original_source_cold_start_continuation"}
	result.Quota, err = observeSourceReconnectQuota(filepath.Join(root, "quota", "quota.json"), *retired.SourceService.Quota)
	if result.Quota != "original_empty_ledger" {
		result.Requires = append(result.Requires, "original_source_cold_quota_binding")
	}
	return result, err
}

func observeSourceReconnectQuota(currentPath string, retired loopruntime.SessionReadbackFileRef) (string, error) {
	var ledger struct {
		Schema  int                        `json:"schema"`
		Maximum int                        `json:"maximum"`
		Policy  string                     `json:"worker_admission_policy"`
		Leases  map[string]json.RawMessage `json:"leases"`
	}
	current, err := loopruntime.ReadSessionReadbackFile(currentPath, &ledger)
	if err != nil || ledger.Schema != 3 || ledger.Maximum != admission.DefaultWorkerLimit ||
		ledger.Policy != admission.WorkerAdmissionPolicy || ledger.Leases == nil {
		return "unresolved", errors.Join(errors.New("original Source current quota policy cannot be verified"), err)
	}
	if len(ledger.Leases) != 0 {
		return "leases_remain", nil
	}
	if current.SHA256 != retired.SHA256 {
		return "empty_with_different_digest", nil
	}
	return "original_empty_ledger", nil
}

// The original maintenance epoch already saved these bytes before the worktree
// was reclaimed. Only the read-only reconnect probe accepts that same digest.
func verifySourceReconnectFiles(p hostMaintenancePlan, op hostOperatorPlan) error {
	if _, err := os.Lstat(op.Config.Path); !os.IsNotExist(err) {
		return verifySourcePolicyHoldFiles(op)
	}
	archive := filepath.Join(p.Root, "maintenance", p.PlanSHA, "original-config.toml")
	ref, err := loopruntime.ReadSessionReadbackFile(archive, nil)
	if err != nil || ref.Path != archive || ref.SHA256 != op.Config.SHA256 {
		return errors.Join(errors.New("original Source archived configuration evidence differs"), err)
	}
	return loopruntime.VerifySessionReadbackFiles(map[string]loopruntime.SessionReadbackFileRef{
		"request": op.Request, "config": ref, "profile": op.Profile,
	})
}

func verifyColdSourceAbsence(g hostGeneration, resident admission.Resident, groupAbsent func(int) (bool, error), deploymentAbsent func() error) error {
	for _, pid := range []int{g.Process.PID, resident.PID, resident.ProcessGroup} {
		if pid <= 1 {
			return errors.New("original Source process identity is incomplete")
		}
		absent, err := groupAbsent(pid)
		if err != nil || !absent {
			return errors.Join(errors.New("original Source process or its process group is still live or unknown"), err)
		}
	}
	return deploymentAbsent()
}

func observeColdSourceDeployment(ctx context.Context, spec loopruntime.OpenShellGatewaySpec) error {
	endpoint, err := url.Parse(spec.Binding.Gateway)
	if err != nil || endpoint.Scheme != "https" || !net.ParseIP(endpoint.Hostname()).IsLoopback() || endpoint.Port() == "" {
		return errors.New("original local Source endpoint is unverified")
	}
	dialer := net.Dialer{Timeout: time.Second}
	c, err := dialer.DialContext(ctx, "tcp", endpoint.Host)
	if err == nil {
		_ = c.Close()
		return errors.New("original Source endpoint has a listener")
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return errors.New("original Source listener absence cannot be observed")
	}
	var dbURL, stateDir string
	for _, entry := range spec.Resident.Environment {
		name, val, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch name {
		case "OPENSHELL_DB_URL":
			dbURL = val
		case "XDG_STATE_HOME":
			stateDir = val
		}
	}
	db, err := url.Parse(dbURL)
	if err != nil || db.Scheme != "sqlite" || db.Host != "" || db.User != nil || !filepath.IsAbs(stateDir) ||
		filepath.Dir(db.Path) != stateDir || filepath.Clean(db.Path) != db.Path {
		return errors.New("original Source SQLite deployment is unverified")
	}
	paths := []string{db.Path}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		p := db.Path + suffix
		if _, err = os.Lstat(p); err == nil {
			paths = append(paths, p)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	for _, p := range paths {
		resolved, err := filepath.EvalSymlinks(p)
		if err != nil || resolved != p {
			return errors.New("original Source SQLite file is missing or aliased")
		}
	}
	check, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	raw, err := exec.CommandContext(check, "/usr/sbin/lsof", append([]string{"-nP", "-Fp", "--"}, paths...)...).CombinedOutput()
	var exit *exec.ExitError
	if check.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() != 1 || len(strings.TrimSpace(string(raw))) != 0 {
		return errors.New("original Source SQLite writer absence is unresolved or a process still holds it")
	}
	return nil
}

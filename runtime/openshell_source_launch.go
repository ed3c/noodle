package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"debug/macho"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
	pb "github.com/NVIDIA/OpenShell/sdk/go/proto/openshellv1"
	"github.com/poteto/noodle/internal/filex"
	"github.com/poteto/noodle/internal/lockfile"
	"google.golang.org/grpc"
)

// OpenShellSourceLaunchResult records a local Source launch decision. A start
// accepted by launchd still needs provider readback before a worker may resume.
type OpenShellSourceLaunchResult struct {
	Owner     string   `json:"owner"`
	Status    string   `json:"status"`
	Gateway   string   `json:"gateway,omitempty"`
	Workspace string   `json:"workspace,omitempty"`
	Label     string   `json:"label,omitempty"`
	Requires  string   `json:"requires,omitempty"`
	Effects   []string `json:"effects"`
}

type openShellSourceLaunchRegistration struct {
	Version       int                    `json:"version"`
	SourceBinding string                 `json:"source_binding"`
	Address       string                 `json:"address"`
	Workspace     string                 `json:"workspace"`
	Label         string                 `json:"label"`
	Plist         SessionReadbackFileRef `json:"plist"`
	Gateway       SessionReadbackFileRef `json:"gateway"`
	Config        SessionReadbackFileRef `json:"config"`
	CA            SessionReadbackFileRef `json:"client_ca"`
	ServerCert    SessionReadbackFileRef `json:"server_cert"`
	ServerKey     SessionReadbackFileRef `json:"server_key"`
}

type openShellSourceLaunchAgent struct {
	Label                                       string
	ProgramArguments                            []string
	WorkingDirectory                            string
	EnvironmentVariables                        map[string]string
	Program, UserName, GroupName, RootDirectory string
	Disabled, EnableGlobbing                    bool
	Sockets                                     json.RawMessage `json:",omitempty"`
	MachServices                                json.RawMessage `json:",omitempty"`
}

type openShellSourceLaunchState struct {
	stopped bool
	runs    uint64
}

type openShellSourceLaunchPending struct {
	Registration openShellSourceLaunchRegistration `json:"registration"`
	Runs         uint64                            `json:"runs"`
}

type openShellSourceLaunch struct {
	agents, registry, domain string
	uid                      int
	control                  func(context.Context, ...string) ([]byte, error)
	decode                   func(context.Context, []byte) ([]byte, error)
	probe                    func(context.Context, string) error
	health                   func(context.Context, OpenShellCredentialSource) bool
}

func nativeOpenShellSourceLaunch() (openShellSourceLaunch, error) {
	if goruntime.GOOS != "darwin" || os.Getuid() <= 0 || os.Getuid() != os.Geteuid() {
		return openShellSourceLaunch{}, errors.New("source launch requires the macOS user LaunchAgent owner")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return openShellSourceLaunch{}, err
	}
	config, err := os.UserConfigDir()
	if err != nil {
		return openShellSourceLaunch{}, err
	}
	return openShellSourceLaunch{
		agents: filepath.Join(home, "Library", "LaunchAgents"), registry: filepath.Join(config, "noodle", "openshell-source-launch"),
		domain: "gui/" + strconv.Itoa(os.Getuid()), uid: os.Getuid(),
		control: func(ctx context.Context, args ...string) ([]byte, error) {
			return openShellSourceLaunchCommand(ctx, nil, "/bin/launchctl", args...)
		},
		decode: func(ctx context.Context, data []byte) ([]byte, error) {
			return openShellSourceLaunchCommand(ctx, data, "/usr/bin/plutil", "-convert", "json", "-o", "-", "-")
		},
		probe: openShellSourceLaunchProbe, health: openShellSourceLaunchHealth,
	}, nil
}

func openShellSourceLaunchCommand(ctx context.Context, stdin []byte, binary string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, args...)
	command.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin"}
	if stdin != nil {
		command.Stdin = bytes.NewReader(stdin)
	}
	return command.Output()
}

func newOpenShellSourceLaunchResult(source OpenShellCredentialSource) OpenShellSourceLaunchResult {
	return OpenShellSourceLaunchResult{Owner: "macos.launchd", Workspace: source.Workspace, Effects: []string{}}
}

// RegisterOpenShellSourceLaunch pins an already loaded user LaunchAgent to the
// exact credential source. It writes Noodle configuration and never starts it.
func RegisterOpenShellSourceLaunch(ctx context.Context, source OpenShellCredentialSource, plistPath string) (OpenShellSourceLaunchResult, error) {
	owner, err := nativeOpenShellSourceLaunch()
	if err != nil {
		result := newOpenShellSourceLaunchResult(source)
		result.Status, result.Requires = "blocked", "macos_launch_agent_owner"
		return result, err
	}
	return owner.register(ctx, source, plistPath)
}

// RecoverOpenShellSource inspects or starts only the current Source's pinned
// and already loaded job after a fresh loopback refusal.
func RecoverOpenShellSource(ctx context.Context, source OpenShellCredentialSource, apply bool) (OpenShellSourceLaunchResult, error) {
	owner, err := nativeOpenShellSourceLaunch()
	if err != nil {
		result := newOpenShellSourceLaunchResult(source)
		result.Status, result.Requires = "blocked", "macos_launch_agent_owner"
		return result, nil
	}
	return owner.recover(ctx, source, apply)
}

// reconcileOpenShellSourceLaunch may follow a successful provider readback.
// It can settle a pending launch, and has no path to start the service.
func reconcileOpenShellSourceLaunch(ctx context.Context, source OpenShellCredentialSource) []string {
	owner, err := nativeOpenShellSourceLaunch()
	if err != nil {
		return nil
	}
	address, err := openShellSourceLaunchAddress(source)
	if err != nil {
		return nil
	}
	return owner.confirmRecoveredSource(ctx, source, address, false)
}

func openShellSourceLaunchAddress(source OpenShellCredentialSource) (string, error) {
	u, err := url.Parse(source.Gateway)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("source launch requires a local HTTPS endpoint")
	}
	address, err := netip.ParseAddrPort(u.Host)
	if err != nil || !address.Addr().IsLoopback() || address.Addr().Zone() != "" || address.Port() == 0 {
		return "", errors.New("source launch requires an explicit loopback IP and port")
	}
	digest, err := hex.DecodeString(source.BindingSHA256)
	if err != nil || len(digest) != sha256.Size || hex.EncodeToString(digest) != source.BindingSHA256 || strings.TrimSpace(source.Workspace) != source.Workspace || source.Workspace == "" {
		return "", errors.New("source launch requires an exact credential source binding")
	}
	return address.String(), nil
}

func (o openShellSourceLaunch) register(ctx context.Context, source OpenShellCredentialSource, plist string) (OpenShellSourceLaunchResult, error) {
	result := newOpenShellSourceLaunchResult(source)
	address, err := openShellSourceLaunchAddress(source)
	if err != nil {
		result.Status, result.Requires = "blocked", "exact_local_source"
		return result, err
	}
	result.Gateway = "https://" + address
	record, job, err := o.readAgent(ctx, source, address, plist)
	if err != nil {
		result.Status, result.Requires = "blocked", "matching_source_launch_agent"
		return result, err
	}
	result.Label = record.Label
	if _, err := o.jobState(ctx, record, job); err != nil {
		result.Status, result.Requires = "blocked", "matching_loaded_launch_agent"
		return result, err
	}
	if err := o.ensureRegistry(); err != nil {
		result.Status, result.Requires = "blocked", "private_source_registry"
		return result, err
	}
	path := o.registrationPath(source)
	lock, err := o.lock(path)
	if err != nil {
		result.Status, result.Requires = "blocked", "source_launch_lock"
		return result, err
	}
	defer lock.Close()
	current, err := o.registration(source)
	switch {
	case err == nil && current == record:
		result.Status = "registered"
		return result, nil
	case !errors.Is(err, os.ErrNotExist):
		result.Status, result.Requires = "blocked", "original_source_registration"
		return result, errors.New("source binding already has a different or unreadable launch registration")
	}

	if err := ctx.Err(); err != nil {
		result.Status, result.Requires = "blocked", "active_source_recovery_context"
		return result, err
	}
	data, err := json.Marshal(record)
	if err == nil {
		err = filex.WriteFileAtomicDurable(path, data)
	}
	if err != nil {
		result.Status, result.Requires = "unknown", "source_registration_readback"
		return result, err
	}
	result.Status, result.Effects = "registered", []string{"source_launch_registered"}
	return result, nil
}

func (o openShellSourceLaunch) recover(ctx context.Context, source OpenShellCredentialSource, apply bool) (OpenShellSourceLaunchResult, error) {
	result := newOpenShellSourceLaunchResult(source)
	address, err := openShellSourceLaunchAddress(source)
	if err != nil {
		result.Status, result.Requires = "blocked", "exact_local_source"
		return result, nil
	}
	result.Gateway = "https://" + address
	probe := func(locked bool) bool {
		switch err := o.probe(ctx, address); {
		case err == nil:
			if o.health(ctx, source) {
				result.Status, result.Requires = "ready", ""
				if apply {
					result.Effects = o.confirmRecoveredSource(ctx, source, address, locked)
				}
			} else {
				result.Status, result.Requires = "unknown", "authenticated_source_readback"
			}
		case errors.Is(err, syscall.ECONNREFUSED):
			return false
		default:
			result.Status, result.Requires = "unknown", "source_socket_readback"
		}
		return true
	}
	if probe(false) {
		return result, nil
	}
	record, err := o.registration(source)
	if err != nil || record.Address != address || record.Workspace != source.Workspace {
		result.Status, result.Requires = "blocked", "exact_source_launch_registration"
		return result, nil
	}
	result.Label = record.Label
	if apply {
		lock, err := o.lock(o.registrationPath(source))
		if err != nil {
			result.Status, result.Requires = "blocked", "source_launch_lock"
			return result, nil
		}
		defer lock.Close()
		current, err := o.registration(source)
		if err != nil || current != record {
			result.Status, result.Requires = "blocked", "original_source_registration"
			return result, nil
		}
	}
	current, job, err := o.readAgent(ctx, source, address, record.Plist.Path)
	if err != nil || current != record {
		result.Status, result.Requires = "blocked", "original_source_launch_agent"
		return result, nil
	}
	state, err := o.jobState(ctx, record, job)
	if err != nil {
		result.Status, result.Requires = "unknown", "matching_loaded_launch_agent"
		return result, nil
	}
	if !state.stopped {
		result.Status, result.Requires = "blocked", "source_agent_readiness"
		return result, nil
	}
	enabled, err := o.jobEnabled(ctx, record.Label)
	if err != nil {
		result.Status, result.Requires = "unknown", "source_agent_enablement_readback"
		return result, nil
	}
	if !enabled {
		result.Status, result.Requires = "blocked", "enabled_source_launch_agent"
		return result, nil
	}
	if probe(apply) {
		return result, nil
	}
	pendingPath := o.registrationPath(source) + ".pending"
	pending, err := o.pendingLaunch(pendingPath)
	if !errors.Is(err, os.ErrNotExist) {
		result.Status, result.Requires = "unknown", "source_launch_readback"
		if err == nil && pending.Registration == record && state.runs > pending.Runs {
			result.Requires = "source_agent_exited_after_launch"
		}
		return result, nil
	}
	if !apply {
		result.Status = "eligible"
		return result, nil
	}
	if err := ctx.Err(); err != nil {
		result.Status, result.Requires = "blocked", "active_source_recovery_context"
		return result, nil
	}
	data, err := json.Marshal(openShellSourceLaunchPending{Registration: record, Runs: state.runs})
	if err == nil {
		err = filex.WriteFileAtomicDurable(pendingPath, data)
	}
	if err != nil {
		result.Status, result.Requires = "unknown", "source_launch_checkpoint"
		return result, nil
	}
	if _, err := o.control(ctx, "kickstart", o.domain+"/"+record.Label); err != nil {
		result.Status, result.Requires = "unknown", "source_launch_readback"
		result.Effects = []string{"source_launch_outcome_unknown"}
		return result, nil
	}
	result.Status, result.Requires = "started", "authenticated_source_readback"
	result.Effects = []string{"source_launch_requested"}
	if err := removeOpenShellSourceLaunchPending(pendingPath); err != nil {
		result.Requires = "source_launch_checkpoint_readback"
	}
	return result, nil
}

func (o openShellSourceLaunch) pendingLaunch(path string) (openShellSourceLaunchPending, error) {
	var pending openShellSourceLaunchPending
	data, _, err := o.file(path, 64<<10, false)
	if err != nil {
		return pending, err
	}
	err = json.Unmarshal(data, &pending)
	return pending, err
}

func (o openShellSourceLaunch) confirmRecoveredSource(ctx context.Context, source OpenShellCredentialSource, address string, locked bool) []string {
	effects := []string{}
	path := o.registrationPath(source)
	pendingPath := path + ".pending"
	if _, err := os.Lstat(pendingPath); err != nil {
		return effects
	}
	if !locked {
		if err := o.privateDirectory(o.registry); err != nil {
			return effects
		}
		lock, err := o.lock(path)
		if err != nil {
			return effects
		}
		defer lock.Close()
	}
	record, err := o.registration(source)
	if err != nil || record.Address != address || record.Workspace != source.Workspace {
		return effects
	}
	pending, err := o.pendingLaunch(pendingPath)
	if err == nil && record == pending.Registration && o.health(ctx, source) && removeOpenShellSourceLaunchPending(pendingPath) == nil {
		effects = append(effects, "source_launch_reconciled")
	}
	return effects
}

func removeOpenShellSourceLaunchPending(path string) error {
	if err := os.Remove(path); err != nil {
		return err
	}
	return filex.SyncDir(filepath.Dir(path))
}

func (o openShellSourceLaunch) ensureRegistry() error {
	if err := os.MkdirAll(o.registry, 0o700); err != nil {
		return err
	}
	return o.privateDirectory(o.registry)
}

func (o openShellSourceLaunch) registrationPath(source OpenShellCredentialSource) string {
	return filepath.Join(o.registry, source.BindingSHA256+".json")
}

func (o openShellSourceLaunch) registration(source OpenShellCredentialSource) (openShellSourceLaunchRegistration, error) {
	var record openShellSourceLaunchRegistration
	if err := o.privateDirectory(o.registry); err != nil {
		return record, err
	}
	path := o.registrationPath(source)
	data, _, err := o.file(path, 64<<10, false)
	if err != nil {
		return record, err
	}
	if err := json.Unmarshal(data, &record); err != nil || record.Version != 1 || record.SourceBinding != source.BindingSHA256 {
		return record, errors.New("source launch registration is invalid")
	}
	return record, nil
}

func (o openShellSourceLaunch) lock(path string) (*lockfile.Lock, error) {
	path += ".lock"
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || !openShellSourceFileOwned(info, o.uid) || info.Mode().Perm()&0o022 != 0 {
			return nil, errors.New("source launch lock is not owned by the user")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return lockfile.TryLock(path)
}

func (o openShellSourceLaunch) readAgent(ctx context.Context, source OpenShellCredentialSource, address, path string) (record openShellSourceLaunchRegistration, job openShellSourceLaunchAgent, err error) {
	if filepath.Dir(path) != o.agents || !filepath.IsAbs(path) {
		return record, job, errors.New("source LaunchAgent must be under the user's Library/LaunchAgents")
	}
	if err := o.privateDirectory(o.agents); err != nil {
		return record, job, err
	}
	plist, plistRef, err := o.file(path, 1<<20, false)
	if err != nil {
		return record, job, err
	}
	data, err := o.decode(ctx, plist)
	if err != nil || json.Unmarshal(data, &job) != nil {
		return record, job, errors.New("invalid source LaunchAgent plist")
	}
	if !openShellSourceLaunchLabel(job.Label) || filepath.Base(path) != job.Label+".plist" || job.Program != "" || job.UserName != "" || job.GroupName != "" || job.RootDirectory != "" || job.Disabled || job.EnableGlobbing || job.Sockets != nil || job.MachServices != nil {
		return record, job, errors.New("source LaunchAgent identity or launch controls are unsupported")
	}
	if len(job.ProgramArguments) != 11 || filepath.Base(job.ProgramArguments[0]) != "openshell-gateway" || !filepath.IsAbs(job.WorkingDirectory) {
		return record, job, errors.New("source LaunchAgent must run the native OpenShell Gateway directly")
	}
	flags := make(map[string]string, 5)
	for i := 1; i < len(job.ProgramArguments); i += 2 {
		flags[job.ProgramArguments[i]] = job.ProgramArguments[i+1]
	}
	if flags["--enable-operator-auth"] != "true" || flags["--tls-cert"] == "" || flags["--tls-key"] == "" || flags["--tls-client-ca"] == "" || flags["--config"] == "" {
		return record, job, errors.New("source LaunchAgent operator authentication arguments differ")
	}
	// Native service integration stays bound to its original configuration and trust root.
	configuration, configRef, err := o.file(flags["--config"], 2<<20, false)
	if err != nil {
		return record, job, err
	}
	var document struct {
		OpenShell struct {
			Gateway struct {
				BindAddress string `toml:"bind_address"`
			} `toml:"gateway"`
		} `toml:"openshell"`
	}
	if err := toml.Unmarshal(configuration, &document); err != nil || document.OpenShell.Gateway.BindAddress != address {
		return record, job, errors.New("source Gateway TOML does not bind the exact loopback endpoint")
	}
	ca, caRef, err := o.file(flags["--tls-client-ca"], 1<<20, false)
	if err != nil {
		return record, job, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) || source.TLS.RootCAs == nil || !roots.Equal(source.TLS.RootCAs) {
		return record, job, errors.New("source Gateway TLS trust binding differs")
	}
	_, serverCert, err := o.file(flags["--tls-cert"], 1<<20, false)
	if err != nil {
		return record, job, err
	}
	_, serverKey, err := o.file(flags["--tls-key"], 1<<20, false)
	if err != nil {
		return record, job, err
	}
	_, gatewayRef, err := o.file(job.ProgramArguments[0], 1<<30, true)
	if err != nil {
		return record, job, err
	}
	return openShellSourceLaunchRegistration{
		Version: 1, SourceBinding: source.BindingSHA256, Address: address, Workspace: source.Workspace, Label: job.Label,
		Plist: plistRef, Gateway: gatewayRef, Config: configRef, CA: caRef, ServerCert: serverCert, ServerKey: serverKey,
	}, job, nil
}

func openShellSourceLaunchLabel(label string) bool {
	return len(label) > 0 && len(label) <= 150 && label[0] != '-' &&
		strings.Trim(label, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._-") == ""
}

func (o openShellSourceLaunch) jobState(ctx context.Context, record openShellSourceLaunchRegistration, agent openShellSourceLaunchAgent) (openShellSourceLaunchState, error) {
	var state openShellSourceLaunchState
	service := o.domain + "/" + record.Label
	data, err := o.control(ctx, "print", service)
	if err != nil {
		return state, errors.New("source LaunchAgent is unavailable in the original user domain")
	}
	lines := strings.Split(string(data), "\n")
	if lines[0] != service+" = {" {
		return state, errors.New("source launchd readback identity differs")
	}
	fields := make(map[string]string)
	var args []string
	env := make(map[string]string)
	for index := 1; index < len(lines); index++ {
		line := strings.TrimPrefix(lines[index], "\t")
		if line == "arguments = {" || line == "environment = {" {
			arguments := line == "arguments = {"
			for index++; index < len(lines) && lines[index] != "\t}"; index++ {
				item, ok := strings.CutPrefix(lines[index], "\t\t")
				if !ok {
					return state, errors.New("source launchd readback is malformed")
				}
				if arguments {
					args = append(args, item)
				} else if key, value, ok := strings.Cut(item, " => "); ok {
					env[key] = value
				}
			}
		} else if line != lines[index] && !strings.HasPrefix(line, "\t") {
			if key, value, ok := strings.Cut(line, " = "); ok {
				fields[key] = value
			}
		}
	}
	if fields["path"] != record.Plist.Path || fields["program"] != record.Gateway.Path || fields["type"] != "LaunchAgent" ||
		fields["working directory"] != agent.WorkingDirectory || !slices.Equal(args, agent.ProgramArguments) {
		return state, errors.New("source launchd path, executable, or arguments differ")
	}
	for key, value := range agent.EnvironmentVariables {
		if env[key] != value {
			return state, errors.New("source launchd environment differs")
		}
	}
	// launchd adds OSLogRateLimit itself. All job-supplied settings are pinned in the plist.
	for key := range env {
		if _, ok := agent.EnvironmentVariables[key]; !ok && key != "OSLogRateLimit" && key != "XPC_SERVICE_NAME" {
			return state, errors.New("source launchd environment has an unbound setting")
		}
	}
	state.runs, err = strconv.ParseUint(fields["runs"], 10, 64)
	if err != nil {
		return state, errors.New("source launchd run count is unknown")
	}
	switch fields["state"] {
	case "running":
		return state, nil
	case "not running":
		if fields["active count"] == "0" && fields["pid"] == "" {
			state.stopped = true
			return state, nil
		}
	}
	return state, errors.New("source launchd runtime state is unknown")
}

func (o openShellSourceLaunch) jobEnabled(ctx context.Context, label string) (bool, error) {
	data, err := o.control(ctx, "print-disabled", o.domain)
	if err != nil {
		return false, err
	}
	section := strings.TrimSpace(string(data))
	if !strings.HasPrefix(section, "disabled services = {") || !strings.HasSuffix(section, "}") {
		return false, errors.New("source launchd enablement readback is unknown")
	}
	prefix := strconv.Quote(label) + " => "
	for _, line := range strings.Split(section, "\n") {
		if state, ok := strings.CutPrefix(strings.TrimSpace(line), prefix); ok {
			switch state {
			case "enabled":
				return true, nil
			case "disabled":
				return false, nil
			default:
				return false, errors.New("source launchd override is unknown")
			}
		}
	}
	// The loaded job's plist also has to allow it. No domain override means
	// the plist retains its normal launchd enablement.
	return true, nil
}

func (o openShellSourceLaunch) privateDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil || canonical != path || !info.IsDir() || !openShellSourceFileOwned(info, o.uid) || info.Mode().Perm()&0o022 != 0 {
		return errors.New("source launch directory must be canonical and owned by the user")
	}
	return nil
}

func openShellSourceFileOwned(info os.FileInfo, uid int) bool {
	// Unix Stat_t exposes Uid. The native effect remains unavailable on Windows,
	// where FileInfo.Sys has a different shape.
	value := reflect.Indirect(reflect.ValueOf(info.Sys()))
	if value.Kind() != reflect.Struct {
		return false
	}
	field := value.FieldByName("Uid")
	return field.CanUint() && field.Uint() == uint64(uid)
}

func (o openShellSourceLaunch) file(path string, bound int64, native bool) ([]byte, SessionReadbackFileRef, error) {
	ref := SessionReadbackFileRef{}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, ref, errors.New("source launch input must be an absolute canonical path")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, ref, err
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil || canonical != path || !info.Mode().IsRegular() || !openShellSourceFileOwned(info, o.uid) || info.Mode().Perm()&0o022 != 0 || info.Size() > bound {
		return nil, ref, errors.New("source launch input is not a bounded user-owned regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, ref, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, ref, errors.New("source launch input changed during readback")
	}
	if native {
		if opened.Mode().Perm()&0o100 == 0 {
			return nil, ref, errors.New("source Gateway is not executable")
		}
		if _, err := macho.NewFile(file); err != nil {
			if _, fatErr := macho.NewFatFile(file); fatErr != nil {
				return nil, ref, errors.New("source Gateway is not a native Mach-O executable")
			}
		}
	}
	limited := io.LimitReader(file, bound+1)
	digest := sha256.New()
	var data []byte
	var size int64
	if native {
		size, err = io.Copy(digest, limited)
	} else {
		data, err = io.ReadAll(io.TeeReader(limited, digest))
		size = int64(len(data))
	}
	after, afterErr := os.Lstat(path)
	if err != nil || afterErr != nil || !os.SameFile(opened, after) || size != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return nil, ref, errors.New("source launch input changed during readback")
	}
	return data, SessionReadbackFileRef{Path: path, SHA256: hex.EncodeToString(digest.Sum(nil))}, nil
}

func openShellSourceLaunchProbe(ctx context.Context, address string) error {
	dialer := net.Dialer{Timeout: time.Second}
	connection, err := dialer.DialContext(ctx, "tcp", address)
	if err == nil {
		_ = connection.Close()
	}
	return err
}

func openShellSourceLaunchHealth(ctx context.Context, source OpenShellCredentialSource) bool {
	ctx, cancel := context.WithTimeout(ctx, openShellCredentialReadbackTimeout)
	defer cancel()
	connection, err := newOpenShellConnection(source.Gateway, source.TLS)
	if err != nil {
		return false
	}
	defer connection.Close()
	client := pb.NewOpenShellClient(connection)
	health, err := client.Health(ctx, &pb.HealthRequest{}, grpc.WaitForReady(true))
	if err != nil || health.GetStatus() != pb.ServiceStatus_SERVICE_STATUS_HEALTHY {
		return false
	}
	info, err := client.GetGatewayInfo(ctx, &pb.GetGatewayInfoRequest{}, grpc.WaitForReady(true))
	return err == nil && info.GetStatus() == pb.ServiceStatus_SERVICE_STATUS_HEALTHY
}

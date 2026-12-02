package runtime

import (
	"context"
	"crypto/x509"
	"debug/macho"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	pb "github.com/NVIDIA/OpenShell/sdk/go/proto/openshellv1"
	"github.com/poteto/noodle/internal/lockfile"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

type sourceLaunchFixture struct {
	owner    openShellSourceLaunch
	source   OpenShellCredentialSource
	job      openShellSourceLaunchAgent
	plist    string
	config   string
	state    string
	active   int
	runs     int
	pid      string
	printErr error
	startErr error
	override string
	calls    [][]string
}

func newSourceLaunchFixture(t *testing.T) *sourceLaunchFixture {
	t.Helper()
	if goruntime.GOOS == "windows" {
		t.Skip("user LaunchAgent model uses Unix file identities")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, data []byte, mode os.FileMode) string {
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, data, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	security, _ := openShellTestTLS(t)
	ca := security.Certificate.Certificate[1]
	pool := x509.NewCertPool()
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca})
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("test CA is un-decodable")
	}
	security.RootCAs = pool
	fixture := &sourceLaunchFixture{
		source: OpenShellCredentialSource{Gateway: "https://" + address, Workspace: "fixture", TLS: security, BindingSHA256: strings.Repeat("a", 64)},
		state:  "not running",
	}
	// Minimal native executable-format input. The fixture LaunchAgent control
	// checks exact OS argv, so an executable fixture is never launched.
	native := make([]byte, 32)
	binary.LittleEndian.PutUint32(native, macho.Magic64)
	binary.LittleEndian.PutUint32(native[4:], uint32(macho.CpuArm64))
	binary.LittleEndian.PutUint32(native[12:], uint32(macho.TypeExec))
	executable := write("openshell-gateway", native, 0o700)
	fixture.config = write("gateway.toml", []byte("[openshell.gateway]\nbind_address = \""+address+"\"\n"), 0o600)
	fixture.job = openShellSourceLaunchAgent{
		Label: "org.example.original-source", WorkingDirectory: root,
		EnvironmentVariables: map[string]string{"XDG_STATE_HOME": root},
		ProgramArguments: []string{executable, "--config", fixture.config, "--tls-client-ca", write("ca.crt", caPEM, 0o600),
			"--tls-cert", write("server.crt", []byte("test cert"), 0o600), "--tls-key", write("server.key", []byte("test key"), 0o600), "--enable-operator-auth", "true"},
	}
	agents := filepath.Join(root, "LaunchAgents")
	if err := os.Mkdir(agents, 0o700); err != nil {
		t.Fatal(err)
	}
	fixture.plist = filepath.Join(agents, fixture.job.Label+".plist")
	fixture.writeJob(t, fixture.plist)
	fixture.owner = openShellSourceLaunch{
		agents: agents, registry: filepath.Join(root, "noodle", "launch"), domain: "gui/501", uid: os.Getuid(),
		// Production plutil reads the same captured bytes. Fixtures substitute
		// its JSON conversion and keep filesystem and launchd output validation.
		decode: func(_ context.Context, bytes []byte) ([]byte, error) { return bytes, nil },
		probe:  openShellSourceLaunchProbe,
		health: openShellSourceLaunchHealth,
		control: func(_ context.Context, argv ...string) ([]byte, error) {
			fixture.calls = append(fixture.calls, slices.Clone(argv))
			service := "gui/501/" + fixture.job.Label
			if slices.Equal(argv, []string{"kickstart", service}) {
				if fixture.startErr == nil {
					fixture.state, fixture.active, fixture.pid = "running", 1, "42"
					fixture.runs++
				}
				return nil, fixture.startErr
			}
			if slices.Equal(argv, []string{"print-disabled", "gui/501"}) {
				return []byte("\n\tdisabled services = {\n" + fixture.override + "\n\t}\n"), nil
			}
			if !slices.Equal(argv, []string{"print", service}) {
				t.Fatalf("unexpected launchctl call %q", argv)
			}
			pid := ""
			if fixture.pid != "" {
				pid = "\n\tpid = " + fixture.pid
			}
			output := fmt.Sprintf("%s = {\n\tactive count = %d\n\tpath = %s\n\ttype = LaunchAgent\n\tstate = %s\n\tprogram = %s\n\targuments = {\n\t\t%s\n\t}\n\tworking directory = %s\n\tenvironment = {\n\t\tXDG_STATE_HOME => %s\n\t}\n\truns = %d\n%s\n}",
				service, fixture.active, fixture.plist, fixture.state, fixture.job.ProgramArguments[0], strings.Join(fixture.job.ProgramArguments, "\n\t\t"), root, root, fixture.runs, pid)
			return []byte(output), fixture.printErr
		},
	}
	return fixture
}

func (f *sourceLaunchFixture) writeJob(t *testing.T, path string) {
	t.Helper()
	data, err := json.Marshal(f.job)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *sourceLaunchFixture) register(t *testing.T) {
	t.Helper()
	result, err := f.owner.register(t.Context(), f.source, f.plist)
	if err != nil || result.Status != "registered" {
		t.Fatalf("register result %+v, error %v", result, err)
	}
}

func (f *sourceLaunchFixture) launches() int {
	total := 0
	for _, argv := range f.calls {
		if argv[0] == "kickstart" {
			total++
		}
	}
	return total
}

func TestOpenShellSourceLaunchStartsExactStoppedJob(t *testing.T) {
	f := newSourceLaunchFixture(t)
	check := func(apply bool, want string, effects int) OpenShellSourceLaunchResult {
		t.Helper()
		result, err := f.owner.recover(t.Context(), f.source, apply)
		if err != nil || result.Status != want || len(result.Effects) != effects {
			t.Fatalf("apply %v, want %s with %d effects, result %+v, error %v", apply, want, effects, result, err)
		}
		return result
	}
	check(true, "blocked", 0)
	f.register(t)
	registration, err := f.owner.register(t.Context(), f.source, f.plist)
	if err != nil || registration.Status != "registered" || len(registration.Effects) != 0 {
		t.Fatalf("idempotent registration %+v, error %v", registration, err)
	}
	check(false, "eligible", 0)
	if f.launches() != 0 {
		t.Fatal("planning or registration started the service")
	}
	handoff := check(true, "started", 1)
	if handoff.Requires != "authenticated_source_readback" {
		t.Fatalf("launch acceptance promoted to authenticated readiness: %+v", handoff)
	}
	check(true, "blocked", 0)
	if f.launches() != 1 {
		t.Fatalf("expected one exact kickstart, got %d", f.launches())
	}
}

func TestOpenShellSourceLaunchRefusesUnprovedEffects(t *testing.T) {
	tests := []struct {
		name, status, requires string
		change                 func(*testing.T, *sourceLaunchFixture)
	}{
		{"remote", "blocked", "exact_local_source", func(_ *testing.T, f *sourceLaunchFixture) { f.source.Gateway = "https://192.0.2.1:443" }},
		{"another source", "blocked", "exact_source_launch_registration", func(_ *testing.T, f *sourceLaunchFixture) { f.source.BindingSHA256 = strings.Repeat("b", 64) }},
		{"socket unknown", "unknown", "source_socket_readback", func(_ *testing.T, f *sourceLaunchFixture) {
			f.owner.probe = func(context.Context, string) error { return context.DeadlineExceeded }
		}},
		{"active listener", "unknown", "authenticated_source_readback", func(t *testing.T, f *sourceLaunchFixture) {
			addr, err := openShellSourceLaunchAddress(f.source)
			if err != nil {
				t.Fatal(err)
			}
			listener, err := net.Listen("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			f.owner.health = func(context.Context, OpenShellCredentialSource) bool { return false }
			t.Cleanup(func() { _ = listener.Close() })
		}},
		{"launchd identity differs", "unknown", "matching_loaded_launch_agent", func(_ *testing.T, f *sourceLaunchFixture) { f.job.ProgramArguments[2] = f.plist }},
		{"missing job", "unknown", "matching_loaded_launch_agent", func(_ *testing.T, f *sourceLaunchFixture) { f.printErr = errors.New("owner not found") }},
		{"launchd state unknown", "unknown", "matching_loaded_launch_agent", func(_ *testing.T, f *sourceLaunchFixture) { f.state = "waiting" }},
		{"pid present", "unknown", "matching_loaded_launch_agent", func(_ *testing.T, f *sourceLaunchFixture) { f.pid = "42" }},
		{"running", "blocked", "source_agent_readiness", func(_ *testing.T, f *sourceLaunchFixture) { f.state, f.pid = "running", "42" }},
		{"launchd disabled", "blocked", "enabled_source_launch_agent", func(_ *testing.T, f *sourceLaunchFixture) {
			f.override = fmt.Sprintf("\t\t%q => disabled", f.job.Label)
		}},
		{"config drift", "blocked", "original_source_launch_agent", func(t *testing.T, f *sourceLaunchFixture) {
			file, err := os.OpenFile(f.config, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, err = file.WriteString("# changed without changing address\n")
			if err != nil || file.Close() != nil {
				t.Fatal("failed to mutate fixture config", err)
			}
		}},
		{"server TLS identity drift", "blocked", "original_source_launch_agent", func(t *testing.T, f *sourceLaunchFixture) {
			if err := os.WriteFile(f.job.ProgramArguments[8], []byte("replacement key"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"lock held", "blocked", "source_launch_lock", func(t *testing.T, f *sourceLaunchFixture) {
			lock, err := lockfile.TryLock(f.owner.registrationPath(f.source) + ".lock")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lock.Close() })
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newSourceLaunchFixture(t)
			f.register(t)
			test.change(t, f)
			result, err := f.owner.recover(t.Context(), f.source, true)
			if err != nil || result.Status != test.status || result.Requires != test.requires || len(result.Effects) != 0 || f.launches() != 0 {
				t.Fatalf("result %+v, error %v, launch count %d", result, err, f.launches())
			}
		})
	}
}

func TestOpenShellSourceLaunchRechecksTCPBeforeEffect(t *testing.T) {
	f := newSourceLaunchFixture(t)
	f.register(t)
	probes := 0
	f.owner.probe = func(context.Context, string) error {
		probes++
		if probes == 1 {
			return syscall.ECONNREFUSED
		}
		return nil
	}
	f.owner.health = func(context.Context, OpenShellCredentialSource) bool { return false }
	result, err := f.owner.recover(t.Context(), f.source, true)
	if err != nil || result.Status != "unknown" || result.Requires != "authenticated_source_readback" || probes != 2 || f.launches() != 0 {
		t.Fatalf("result %+v, error %v, probes %d, launches %d", result, err, probes, f.launches())
	}
}

func TestOpenShellSourceLaunchReconcilesUnknownKickstart(t *testing.T) {
	f := newSourceLaunchFixture(t)
	f.register(t)
	f.startErr = context.DeadlineExceeded
	check := func(status, requires string, effects int) {
		t.Helper()
		result, err := f.owner.recover(t.Context(), f.source, true)
		if err != nil || result.Status != status || result.Requires != requires || len(result.Effects) != effects {
			t.Fatalf("want %s %s with %d effects, got %+v, err %v", status, requires, effects, result, err)
		}
	}
	check("unknown", "source_launch_readback", 1)
	check("unknown", "source_launch_readback", 0)
	f.runs++
	check("unknown", "source_agent_exited_after_launch", 0)
	if f.launches() != 1 {
		t.Fatalf("uncertainty replayed kickstart %d times", f.launches())
	}
	f.owner.probe = func(context.Context, string) error { return nil }
	f.owner.health = func(context.Context, OpenShellCredentialSource) bool { return true }
	check("ready", "", 1)
	check("ready", "", 0)
	f.owner.probe = openShellSourceLaunchProbe
	f.startErr = nil
	check("started", "authenticated_source_readback", 1)
	if f.launches() != 2 {
		t.Fatalf("authenticated readback should allow later independent outage, launch count %d", f.launches())
	}
}

func TestOpenShellSourceLaunchRecognizesLiveAuthenticatedSource(t *testing.T) {
	f := newSourceLaunchFixture(t)
	sourceTLS, serverTLS := openShellTestTLS(t)
	f.source.TLS = sourceTLS
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.source.Gateway = "https://" + listener.Addr().String()
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(serverTLS)))
	pb.RegisterOpenShellServer(server, &managedGatewayServer{root: t.TempDir(), openShellNativeServer: &openShellNativeServer{}})
	t.Cleanup(server.Stop)
	go func() { _ = server.Serve(listener) }()
	result, err := f.owner.recover(t.Context(), f.source, true)
	if err != nil || result.Status != "ready" || len(result.Effects) != 0 || len(f.calls) != 0 {
		t.Fatalf("result %+v, error %v, launchctl calls %v", result, err, f.calls)
	}
}

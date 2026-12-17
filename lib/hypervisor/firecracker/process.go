package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/paths"
	"gvisor.dev/gvisor/pkg/cleanup"
)

const (
	socketWaitTimeout = 10 * time.Second
	socketPollEvery   = 2 * time.Millisecond
	socketDialTimeout = 100 * time.Millisecond
	launchOutputLimit = 64 << 10
)

func init() {
	hypervisor.RegisterSocketName(hypervisor.TypeFirecracker, "fc.sock")
	hypervisor.RegisterClientFactory(hypervisor.TypeFirecracker, func(socketPath string) (hypervisor.Hypervisor, error) {
		return New(socketPath)
	})
}

// Starter implements hypervisor.VMStarter for Firecracker.
type Starter struct{}

func NewStarter() *Starter {
	return &Starter{}
}

var _ hypervisor.VMStarter = (*Starter)(nil)

func (s *Starter) ValidateConfig(config hypervisor.VMConfig) error {
	return hypervisor.ValidateDirectRawConfig("firecracker", config)
}

func (s *Starter) SocketName() string {
	return "fc.sock"
}

func (s *Starter) GetBinaryPath(p *paths.Paths, version string) (string, error) {
	return resolveBinaryPath(p, version)
}

func (s *Starter) GetVersion(p *paths.Paths) (string, error) {
	if path := getCustomBinaryPath(); path != "" {
		version, err := detectVersion(path)
		if err != nil {
			return "custom", nil
		}
		return version, nil
	}
	return string(defaultVersion), nil
}

func (s *Starter) ResolveVersion(p *paths.Paths, requested string) (string, error) {
	if requested == "" {
		return s.GetVersion(p)
	}
	if _, err := s.GetBinaryPath(p, requested); err != nil {
		return "", err
	}
	return requested, nil
}

func (s *Starter) StartVM(ctx context.Context, p *paths.Paths, version string, socketPath string, config hypervisor.VMConfig) (int, hypervisor.Hypervisor, error) {
	if err := s.ValidateConfig(config); err != nil {
		return 0, nil, fmt.Errorf("validate firecracker config: %w", err)
	}

	// bootConfig holds the paths firecracker sees. Under the jailer those are
	// in-jail paths; the host paths stay in jl for staging.
	binaryPath, err := s.GetBinaryPath(p, version)
	if err != nil {
		return 0, nil, fmt.Errorf("resolve firecracker binary: %w", err)
	}
	bootConfig := config
	var jl *jailLaunch
	if jc := getJailerConfig(); jc.Enabled {
		jailerPath, err := resolveJailerPath(p, version, jc)
		if err != nil {
			return 0, nil, fmt.Errorf("resolve jailer binary: %w", err)
		}
		jl, err = newJailLaunch(socketPath, binaryPath, jailerPath, jailInputsFromConfig(config), jc)
		if err != nil {
			return 0, nil, fmt.Errorf("plan firecracker jail: %w", err)
		}
		bootConfig = jailedVMConfig(config)
	}

	_, processSpan := hypervisor.StartProcessSpan(ctx, hypervisor.TypeFirecracker)
	pid, err := startProcess(binaryPath, socketPath, jl, "")
	hypervisor.FinishTraceSpan(processSpan, err)
	if err != nil {
		return 0, nil, fmt.Errorf("start firecracker process: %w", err)
	}

	cu := cleanup.Make(func() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	})
	defer cu.Clean()

	hv, err := New(socketPath)
	if err != nil {
		return 0, nil, fmt.Errorf("create firecracker client: %w", err)
	}

	if err := hv.configureForBoot(ctx, bootConfig); err != nil {
		return 0, nil, fmt.Errorf("configure firecracker vm: %w", err)
	}
	if err := saveRestoreMetadata(filepath.Dir(socketPath), toNetworkInterfaces(config)); err != nil {
		return 0, nil, fmt.Errorf("persist firecracker restore metadata: %w", err)
	}
	if jl != nil {
		if err := recordJailInputs(filepath.Dir(socketPath), jl.in); err != nil {
			return 0, nil, fmt.Errorf("persist jail inputs: %w", err)
		}
	}
	if err := hv.instanceStart(ctx); err != nil {
		return 0, nil, fmt.Errorf("start firecracker vm: %w", err)
	}

	cu.Release()
	return pid, hv, nil
}

func (s *Starter) RestoreVM(ctx context.Context, p *paths.Paths, version string, socketPath string, snapshotPath string) (int, hypervisor.Hypervisor, error) {
	meta, err := loadRestoreMetadata(filepath.Dir(socketPath))
	if err != nil {
		return 0, nil, fmt.Errorf("load firecracker restore metadata: %w", err)
	}
	jc := getJailerConfig()
	if meta.Jail != nil && !jc.Enabled {
		return 0, nil, fmt.Errorf("restore jailed snapshot with jailer disabled: %w", hypervisor.ErrNotSupported)
	}
	binaryPath, err := s.GetBinaryPath(p, version)
	if err != nil {
		return 0, nil, fmt.Errorf("resolve firecracker binary: %w", err)
	}
	// A jailed VM loads its snapshot from staging links inside the jail.
	var jl *jailLaunch
	loadPath := snapshotPath
	if meta.Jail != nil {
		if meta.SnapshotSourceDataDir != "" {
			return 0, nil, fmt.Errorf("restore jailed fork: %w", hypervisor.ErrNotSupported)
		}
		jailerPath, err := resolveJailerPath(p, version, jc)
		if err != nil {
			return 0, nil, fmt.Errorf("resolve jailer binary: %w", err)
		}
		if jl, err = newJailLaunch(socketPath, binaryPath, jailerPath, *meta.Jail, jc); err != nil {
			return 0, nil, fmt.Errorf("plan firecracker jail: %w", err)
		}
		jl.snapshotDir = snapshotPath
		loadPath = "/" + jailedSnapshotDir
		// A staging link left behind keeps the memory file's link count above one,
		// and the next standby then copies the whole file before its diff.
		defer os.RemoveAll(filepath.Join(jl.root, jailedSnapshotDir))
	}
	_, processSpan := hypervisor.StartProcessSpan(ctx, hypervisor.TypeFirecracker)
	pid, err := startProcess(binaryPath, socketPath, jl, restoreConsoleLog(socketPath))
	hypervisor.FinishTraceSpan(processSpan, err)
	if err != nil {
		return 0, nil, fmt.Errorf("start firecracker process: %w", err)
	}

	cu := cleanup.Make(func() {
		cleanupFailedRestore(pid, socketPath)
	})
	defer cu.Clean()

	hv, err := New(socketPath)
	if err != nil {
		return 0, nil, fmt.Errorf("create firecracker client: %w", err)
	}

	backend := fileSnapshotMemBackend(loadPath)
	targetDataDir := filepath.Dir(socketPath)
	loadSnapshot := func() error {
		return hv.loadSnapshot(ctx, loadPath, meta.NetworkOverrides, backend)
	}
	if needsSnapshotSourceDirAlias(meta, targetDataDir) {
		err = func() error {
			unlockAlias := hypervisor.LockSnapshotSourceAliasMutation()
			defer unlockAlias()
			return withSnapshotSourceDirAlias(meta, targetDataDir, loadSnapshot)
		}()
	} else {
		err = loadSnapshot()
	}
	if err != nil {
		return 0, nil, fmt.Errorf("load firecracker snapshot: %w", err)
	}
	if meta.SnapshotSourceDataDir != "" && !meta.RetainSnapshotSourceDataDirAlias {
		meta.SnapshotSourceDataDir = ""
		if err := saveRestoreMetadataState(filepath.Dir(socketPath), meta); err != nil {
			return 0, nil, fmt.Errorf("clear firecracker snapshot source alias metadata: %w", err)
		}
	}

	cu.Release()
	return pid, hv, nil
}

func cleanupFailedRestore(pid int, socketPath string) {
	_ = syscall.Kill(pid, syscall.SIGKILL)
	_, _ = syscall.Wait4(pid, nil, 0, nil)
	_ = os.Remove(socketPath)
}

func withSnapshotSourceDirAlias(meta *restoreMetadata, targetDataDir string, run func() error) error {
	if meta == nil || meta.SnapshotSourceDataDir == "" {
		return run()
	}

	sourceDataDir := filepath.Clean(meta.SnapshotSourceDataDir)
	targetDataDir = filepath.Clean(targetDataDir)
	if sourceDataDir == targetDataDir {
		return run()
	}
	if rel, err := filepath.Rel(sourceDataDir, targetDataDir); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		return fmt.Errorf("invalid snapshot source alias: target data dir %q must not be nested under source data dir %q", targetDataDir, sourceDataDir)
	}
	if rel, err := filepath.Rel(targetDataDir, sourceDataDir); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		return fmt.Errorf("invalid snapshot source alias: source data dir %q must not be nested under target data dir %q", sourceDataDir, targetDataDir)
	}

	if err := os.MkdirAll(filepath.Dir(sourceDataDir), 0755); err != nil {
		return fmt.Errorf("ensure snapshot source parent dir: %w", err)
	}

	backupDataDir := ""
	if _, err := os.Stat(sourceDataDir); err == nil {
		backupDataDir = fmt.Sprintf("%s.fork-bak.%d", sourceDataDir, time.Now().UnixNano())
		if err := os.Rename(sourceDataDir, backupDataDir); err != nil {
			return fmt.Errorf("backup snapshot source data dir: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat snapshot source data dir: %w", err)
	}

	if err := os.Symlink(targetDataDir, sourceDataDir); err != nil {
		if backupDataDir != "" {
			_ = os.Rename(backupDataDir, sourceDataDir)
		}
		return fmt.Errorf("symlink snapshot source data dir: %w", err)
	}

	runErr := run()

	removeErr := os.Remove(sourceDataDir)
	restoreErr := error(nil)
	if backupDataDir != "" {
		restoreErr = os.Rename(backupDataDir, sourceDataDir)
	}

	if runErr != nil {
		if removeErr != nil {
			return fmt.Errorf("%v; cleanup snapshot source symlink: %w", runErr, removeErr)
		}
		if restoreErr != nil {
			return fmt.Errorf("%v; restore snapshot source data dir: %w", runErr, restoreErr)
		}
		return runErr
	}
	if removeErr != nil {
		return fmt.Errorf("cleanup snapshot source symlink: %w", removeErr)
	}
	if restoreErr != nil {
		return fmt.Errorf("restore snapshot source data dir: %w", restoreErr)
	}
	return nil
}

func needsSnapshotSourceDirAlias(meta *restoreMetadata, targetDataDir string) bool {
	if meta == nil || meta.SnapshotSourceDataDir == "" {
		return false
	}
	sourceDataDir := filepath.Clean(meta.SnapshotSourceDataDir)
	targetDataDir = filepath.Clean(targetDataDir)
	return sourceDataDir != targetDataDir
}

// restoreConsoleLog returns the app log of the instance that owns socketPath.
// A restore cannot pass it to PUT /serial: firecracker opens a serial path
// without O_APPEND and would overwrite the output from before the snapshot,
// starting at byte 0. With no serial path, firecracker writes the guest console
// to its stdout, so restore points stdout at this file instead.
func restoreConsoleLog(socketPath string) string {
	return filepath.Join(filepath.Dir(socketPath), "logs", "app.log")
}

// startProcess starts firecracker (or the jailer when jl is set) and waits for its API socket.
// Firecracker's stdout goes to consoleLog, opened for append, when it is set, and
// to vmm.log otherwise; with consoleLog it logs warnings and errors only. Its
// stderr always goes to vmm.log.
func startProcess(binaryPath string, socketPath string, jl *jailLaunch, consoleLog string) (int, error) {
	if isSocketInUse(socketPath) {
		return 0, fmt.Errorf("socket already in use, firecracker may already be running at %s", socketPath)
	}
	_ = os.Remove(socketPath)

	instanceDir := filepath.Dir(socketPath)
	if err := os.MkdirAll(filepath.Join(instanceDir, "logs"), 0755); err != nil {
		return 0, fmt.Errorf("create logs directory: %w", err)
	}

	vmmLogPath := filepath.Join(instanceDir, "logs", "vmm.log")
	vmmLogFile, err := os.OpenFile(vmmLogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return 0, fmt.Errorf("create vmm log file: %w", err)
	}
	defer vmmLogFile.Close()

	// Firecracker's info log shares stdout with the console. A console on stdout
	// gets warnings and errors only, not a dozen lines per launch and exit.
	var fcArgs []string
	if consoleLog != "" {
		fcArgs = []string{"--level", "Warning"}
	}

	// Use Command (not CommandContext) so the VMM survives request-scoped context cancellation.
	var cmd *exec.Cmd
	if jl != nil {
		if err := jl.prepare(socketPath); err != nil {
			return 0, fmt.Errorf("prepare firecracker jail: %w", err)
		}
		cmd = exec.Command(jl.jailerPath, jl.args(fcArgs...)...)
	} else {
		cmd = exec.Command(binaryPath, append([]string{"--api-sock", socketPath}, fcArgs...)...)
	}
	stdout := vmmLogFile
	var consoleFile *os.File
	var consoleStart int64
	if consoleLog != "" {
		if consoleFile, err = openConsoleLog(consoleLog, jl); err != nil {
			return 0, fmt.Errorf("open console log: %w", err)
		}
		defer consoleFile.Close()
		if consoleStart, err = consoleFile.Seek(0, io.SeekEnd); err != nil {
			return 0, fmt.Errorf("find end of console log: %w", err)
		}
		stdout = consoleFile
	}
	// The jailer clears its environment before exec'ing firecracker, so this
	// only reaches an unjailed firecracker.
	cmd.Env = hypervisor.ProcessEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout = stdout
	cmd.Stderr = vmmLogFile

	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start firecracker: %w", err)
	}

	if err := waitForSocket(socketPath, socketWaitTimeout, cmd.Process.Pid); err != nil {
		if data, readErr := os.ReadFile(vmmLogPath); readErr == nil && len(data) > 0 {
			err = fmt.Errorf("%w; vmm.log: %s", err, string(data))
		}
		if consoleFile != nil {
			if out := launchOutputSince(consoleFile, consoleStart); out != "" {
				err = fmt.Errorf("%w; %s: %s", err, filepath.Base(consoleLog), out)
			}
		}
		// The caller gets no pid to clean up, and a process left running would
		// keep writing to the instance's logs. An exited one is already reaped,
		// and its pid may belong to another process by now.
		if !errors.Is(err, errExitedBeforeSocket) {
			cleanupFailedRestore(cmd.Process.Pid, socketPath)
		}
		return 0, err
	}

	return cmd.Process.Pid, nil
}

// openConsoleLog opens the file a restored firecracker writes its console to,
// for append, and for reading back what a failed launch wrote. A jailed VM's app.log is a link to serial.log in the jail, and the
// jailed user owns the jail root, so it could swap serial.log for a link to a
// host file. The jail's file is therefore opened directly, without following a
// link, and only if it is a regular file with no other names.
func openConsoleLog(consoleLog string, jl *jailLaunch) (*os.File, error) {
	if jl == nil {
		return os.OpenFile(consoleLog, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0644)
	}
	path := filepath.Join(jl.root, jailedSerialLog)
	// O_NONBLOCK keeps a planted FIFO from blocking the open.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0644)
	if err != nil {
		return nil, err
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		f.Close()
		return nil, err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Nlink != 1 {
		f.Close()
		return nil, fmt.Errorf("jailed console log %s is not a regular file with one link", path)
	}
	return f, nil
}

// launchOutputSince returns what the console log holds from offset on, so a
// failed launch reports its own output and not the log from before it. It
// reads the descriptor startProcess opened, not the path, which a jailed
// process can repoint.
func launchOutputSince(log io.ReaderAt, offset int64) string {
	data, err := io.ReadAll(io.NewSectionReader(log, offset, launchOutputLimit))
	if err != nil {
		return ""
	}
	return string(data)
}

func isSocketInUse(socketPath string) bool {
	conn, err := net.DialTimeout("unix", socketPath, socketDialTimeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

var errExitedBeforeSocket = errors.New("firecracker exited before its API socket was ready")

// waitForSocket waits for the process pid to accept connections on path. It
// fails as soon as the process exits, which reaps it.
func waitForSocket(path string, timeout time.Duration, pid int) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("unix", path, socketDialTimeout)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		var status syscall.WaitStatus
		if reaped, _ := syscall.Wait4(pid, &status, syscall.WNOHANG, nil); reaped == pid {
			return fmt.Errorf("%w (%s)", errExitedBeforeSocket, exitStatus(status))
		}
		time.Sleep(socketPollEvery)
	}
	return fmt.Errorf("timeout waiting for socket")
}

func exitStatus(status syscall.WaitStatus) string {
	if status.Signaled() {
		return "signal " + status.Signal().String()
	}
	return fmt.Sprintf("exit code %d", status.ExitStatus())
}

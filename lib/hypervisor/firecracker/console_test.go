package firecracker

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/paths"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	fakeConsoleLine = "guest console after restore\n"
	// fakeExitMarker, beside the socket, makes the fake exit without listening.
	fakeExitMarker = "fake-exit"
)

// fakeVMMLine is what the fake firecracker writes to stderr: the arguments it
// was given after its API socket.
func fakeVMMLine(args ...string) string {
	return "firecracker args: " + strings.Join(args, " ") + "\n"
}

// TestMain lets the test binary stand in for firecracker: startProcess runs it
// with --api-sock, which go test never passes.
func TestMain(m *testing.M) {
	if len(os.Args) >= 3 && os.Args[1] == "--api-sock" {
		runFakeFirecracker(os.Args[2], os.Args[3:])
		return
	}
	os.Exit(m.Run())
}

// runFakeFirecracker writes one line to each output, then accepts every API
// request until it is killed.
func runFakeFirecracker(socketPath string, args []string) {
	_, _ = os.Stdout.WriteString(fakeConsoleLine)
	_, _ = os.Stderr.WriteString(fakeVMMLine(args...))
	if _, err := os.Stat(filepath.Join(filepath.Dir(socketPath), fakeExitMarker)); err == nil {
		os.Exit(1)
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		os.Exit(1)
	}
	_ = http.Serve(listener, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	os.Exit(1)
}

func TestStartProcessConsoleOutput(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)

	const earlier = "line 1 before standby\nline 2 before standby\nline 3 before standby\n"
	tests := []struct {
		name    string
		console bool
		wantApp string
		wantVMM string
	}{
		{name: "boot", console: false, wantApp: earlier, wantVMM: fakeConsoleLine + fakeVMMLine()},
		// Firecracker's info log would land in app.log, so it logs warnings only.
		{name: "restore", console: true, wantApp: earlier + fakeConsoleLine, wantVMM: fakeVMMLine("--level", "Warning")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			socketPath := filepath.Join(dir, "fc.sock")
			appLog := filepath.Join(dir, "logs", "app.log")
			require.NoError(t, os.MkdirAll(filepath.Dir(appLog), 0755))
			require.NoError(t, os.WriteFile(appLog, []byte(earlier), 0644))

			consoleLog := ""
			if tt.console {
				consoleLog = appLog
			}
			pid, err := startProcess(self, socketPath, nil, consoleLog)
			require.NoError(t, err)
			cleanupFailedRestore(pid, socketPath)

			app, err := os.ReadFile(appLog)
			require.NoError(t, err)
			assert.Equal(t, tt.wantApp, string(app))
			vmm, err := os.ReadFile(filepath.Join(dir, "logs", "vmm.log"))
			require.NoError(t, err)
			assert.ElementsMatch(t, strings.SplitAfter(tt.wantVMM, "\n"), strings.SplitAfter(string(vmm), "\n"))
		})
	}
}

func TestStartProcessReportsLaunchThatExits(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, fakeExitMarker), nil, 0644))
	appLog := filepath.Join(dir, "logs", "app.log")
	require.NoError(t, os.MkdirAll(filepath.Dir(appLog), 0755))
	require.NoError(t, os.WriteFile(appLog, []byte("output from before standby\n"), 0644))

	start := time.Now()
	_, err = startProcess(self, filepath.Join(dir, "fc.sock"), nil, appLog)
	require.Error(t, err)

	assert.Less(t, time.Since(start), socketWaitTimeout/2, "an exited launch fails without waiting out the timeout")
	assert.Contains(t, err.Error(), strings.TrimSpace(fakeConsoleLine))
	assert.Contains(t, err.Error(), strings.TrimSpace(fakeVMMLine("--level", "Warning")))
	assert.NotContains(t, err.Error(), "before standby")
}

func TestRestoreVMContinuesAppLog(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)
	SetCustomBinaryPath(self)
	t.Cleanup(func() { SetCustomBinaryPath("") })

	dataDir := t.TempDir()
	p := paths.New(dataDir)
	socketPath := p.InstanceSocket("fc1", "fc.sock")
	const earlier = "output from before standby\n"
	require.NoError(t, os.MkdirAll(p.InstanceLogs("fc1"), 0755))
	require.NoError(t, os.WriteFile(p.InstanceAppLog("fc1"), []byte(earlier), 0644))

	pid, _, err := NewStarter().RestoreVM(context.Background(), p, "", socketPath, p.InstanceSnapshotLatest("fc1"))
	require.NoError(t, err)
	cleanupFailedRestore(pid, socketPath)

	app, err := os.ReadFile(p.InstanceAppLog("fc1"))
	require.NoError(t, err)
	assert.Equal(t, earlier+fakeConsoleLine, string(app))
}

func TestRestoreConsoleLog(t *testing.T) {
	assert.Equal(t, "/data/guests/abc/logs/app.log", restoreConsoleLog("/data/guests/abc/fc.sock"))
}

func TestLaunchOutputSince(t *testing.T) {
	start := int64(len("before\n"))
	assert.Equal(t, "during launch\n", launchOutputSince(strings.NewReader("before\nduring launch\n"), start))

	long := strings.Repeat("x", launchOutputLimit+10)
	assert.Equal(t, long[:launchOutputLimit], launchOutputSince(strings.NewReader("before\n"+long), start))
}

// A failed launch reads its output back from the descriptor it validated, so a
// jailed process that swaps serial.log afterwards cannot redirect that read.
func TestJailedLaunchOutputIgnoresSwappedLog(t *testing.T) {
	dir := t.TempDir()
	fcBinary := writeFile(t, filepath.Join(dir, "bin", "firecracker"), "fc")
	jl, err := newJailLaunch(filepath.Join(dir, "guest", "fc.sock"), fcBinary, "/usr/bin/jailer", jailInputs{}, JailerConfig{})
	require.NoError(t, err)
	serial := writeFile(t, filepath.Join(jl.root, jailedSerialLog), "before\n")
	outside := writeFile(t, filepath.Join(dir, "host-secret"), "host secret\n")

	f, err := openConsoleLog(filepath.Join(dir, "guest", "logs", "app.log"), jl)
	require.NoError(t, err)
	defer f.Close()
	_, err = f.WriteString(fakeConsoleLine)
	require.NoError(t, err)
	require.NoError(t, os.Remove(serial))
	require.NoError(t, os.Symlink(outside, serial))

	assert.Equal(t, fakeConsoleLine, launchOutputSince(f, int64(len("before\n"))))
}

func TestOpenConsoleLogInJail(t *testing.T) {
	const earlier = "output from before standby\n"
	tests := []struct {
		name    string
		plant   func(t *testing.T, serial, outside string)
		wantErr bool
	}{
		{name: "existing log", plant: func(t *testing.T, serial, _ string) {
			require.NoError(t, os.WriteFile(serial, []byte(earlier), 0644))
		}},
		{name: "no log yet", plant: func(*testing.T, string, string) {}},
		{name: "symlink to a host file", wantErr: true, plant: func(t *testing.T, serial, outside string) {
			require.NoError(t, os.Symlink(outside, serial))
		}},
		{name: "hardlink to a host file", wantErr: true, plant: func(t *testing.T, serial, outside string) {
			require.NoError(t, os.Link(outside, serial))
		}},
		{name: "fifo", wantErr: true, plant: func(t *testing.T, serial, _ string) {
			require.NoError(t, syscall.Mkfifo(serial, 0644))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			fcBinary := writeFile(t, filepath.Join(dir, "bin", "firecracker"), "fc")
			jl, err := newJailLaunch(filepath.Join(dir, "guest", "fc.sock"), fcBinary, "/usr/bin/jailer", jailInputs{}, JailerConfig{})
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(jl.root, 0755))
			outside := writeFile(t, filepath.Join(dir, "host-file"), "host\n")
			serial := filepath.Join(jl.root, jailedSerialLog)
			tt.plant(t, serial, outside)

			f, err := openConsoleLog(filepath.Join(dir, "guest", "logs", "app.log"), jl)
			if tt.wantErr {
				require.Error(t, err)
				host, readErr := os.ReadFile(outside)
				require.NoError(t, readErr)
				assert.Equal(t, "host\n", string(host))
				return
			}
			require.NoError(t, err)
			_, err = f.WriteString(fakeConsoleLine)
			require.NoError(t, err)
			require.NoError(t, f.Close())
			got, err := os.ReadFile(serial)
			require.NoError(t, err)
			assert.True(t, strings.HasSuffix(string(got), fakeConsoleLine))
			assert.Equal(t, strings.HasPrefix(tt.name, "existing"), strings.HasPrefix(string(got), earlier))
		})
	}
}

//go:build linux

package instances

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/images"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/kernel/hypeman/lib/resources"
	"github.com/stretchr/testify/require"
)

// exitedVMMHypervisorType stands in for Firecracker: a hypervisor whose
// process exits without removing its API socket. Like Firecracker's client,
// it connects only when queried.
const exitedVMMHypervisorType hypervisor.Type = "exited-vmm-test"

// exitedVMMDialingFactoryType is the same hypervisor with a client factory
// that connects up front, which reaches the other check in state derivation.
const exitedVMMDialingFactoryType hypervisor.Type = "exited-vmm-dialing-factory-test"

type lazyDialHypervisor struct {
	lifecycleNoopHypervisor
	socketPath string
}

func (h lazyDialHypervisor) GetVMInfo(ctx context.Context) (*hypervisor.VMInfo, error) {
	conn, err := net.Dial("unix", h.socketPath)
	if err != nil {
		return nil, fmt.Errorf("get vm info: %w", err)
	}
	conn.Close()
	return h.lifecycleNoopHypervisor.GetVMInfo(ctx)
}

func init() {
	caps := func() hypervisor.Capabilities {
		return hypervisor.Capabilities{LeavesSocketOnExit: true, SupportsSnapshotBaseReuse: true, SupportsConcurrentForkPrepare: true}
	}
	hypervisor.RegisterClientFactory(exitedVMMHypervisorType, func(socketPath string) (hypervisor.Hypervisor, error) {
		return lazyDialHypervisor{lifecycleNoopHypervisor{state: hypervisor.StateRunning}, socketPath}, nil
	})
	hypervisor.RegisterRuntime(exitedVMMHypervisorType, hypervisor.RuntimeRegistration{Capabilities: caps})
	hypervisor.RegisterClientFactory(exitedVMMDialingFactoryType, func(socketPath string) (hypervisor.Hypervisor, error) {
		conn, err := net.Dial("unix", socketPath)
		if err != nil {
			return nil, err
		}
		conn.Close()
		return &lifecycleNoopHypervisor{state: hypervisor.StateRunning}, nil
	})
	hypervisor.RegisterRuntime(exitedVMMDialingFactoryType, hypervisor.RuntimeRegistration{Capabilities: caps})
}

const exitedVMMDeadPID = 1 << 22

// exitedVMMInstance sets up an instance whose hypervisor exited and left its
// socket behind, with the recorded PID dead.
func exitedVMMInstance(t *testing.T, id string) (*manager, *StoredMetadata) {
	t.Helper()
	p := paths.New(t.TempDir())
	m := &manager{paths: p, admissionAllocationsLoaded: true, admissionAllocations: map[string]resources.InstanceAllocation{}}
	require.NoError(t, m.ensureDirectories(id))
	socketDir, err := os.MkdirTemp("/tmp", "hm-vmm-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(socketDir) })
	socket := filepath.Join(socketDir, "fc.sock")
	staleSocket(t, socket)
	pid := exitedVMMDeadPID
	return m, &StoredMetadata{
		Id: id, DataDir: p.InstanceDir(id), SocketPath: socket, HypervisorType: exitedVMMHypervisorType,
		VsockSocket:               filepath.Join(socketDir, "vsock.sock"),
		HypervisorProcessIdentity: HypervisorProcessIdentity{HypervisorPID: &pid},
	}
}

func writeSnapshot(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "state"), []byte("x"), 0644))
}

func TestExitedHypervisorIsStopped(t *testing.T) {
	for _, hvType := range []hypervisor.Type{exitedVMMHypervisorType, exitedVMMDialingFactoryType} {
		t.Run(string(hvType), func(t *testing.T) { testExitedHypervisorIsStopped(t, hvType) })
	}
}

func testExitedHypervisorIsStopped(t *testing.T, hvType hypervisor.Type) {
	m, stored := exitedVMMInstance(t, "exited-vmm")
	stored.HypervisorType = hvType
	derive := func() State { return m.deriveStateWithoutHydration(context.Background(), stored).State }

	require.Equal(t, StateStopped, derive())

	writeSnapshot(t, m.paths.InstanceSnapshotLatest(stored.Id))
	require.Equal(t, StateStopped, derive(), "a snapshot beside a socket left by an exit was not written by a finished standby")

	livePID := os.Getpid()
	stored.HypervisorPID = &livePID
	require.Equal(t, StateUnknown, derive(), "a live hypervisor is not presumed exited")

	stored.HypervisorPID = nil
	require.Equal(t, StateUnknown, derive(), "without a recorded process there is no proof it exited")

	pid := exitedVMMDeadPID
	stored.HypervisorPID = &pid
	stored.HypervisorType = shimGoneHypervisorType
	require.Equal(t, StateUnknown, derive(), "hypervisors that remove their socket on exit are unchanged")
}

func TestHypervisorExitedRequiresRefusedConnection(t *testing.T) {
	pid := exitedVMMDeadPID
	stored := &StoredMetadata{HypervisorType: exitedVMMHypervisorType, HypervisorProcessIdentity: HypervisorProcessIdentity{HypervisorPID: &pid}}
	refused := &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	require.True(t, hypervisorExited(stored, fmt.Errorf("get vm info: %w", refused)))
	require.False(t, hypervisorExited(stored, context.DeadlineExceeded), "a busy hypervisor times out; that is not proof it exited")
	require.False(t, hypervisorExited(stored, nil))
	stored.MacOS = &images.MacOSImage{}
	require.False(t, hypervisorExited(stored, refused), "macOS guests follow macOSShimGone")
}

func TestHypervisorProcessGone(t *testing.T) {
	pid := exitedVMMDeadPID
	live := os.Getpid()
	var current HypervisorProcessIdentity
	current.Set(live)
	require.NotZero(t, current.HypervisorStartTime)

	tests := []struct {
		name string
		id   HypervisorProcessIdentity
		want bool
	}{
		{"no recorded process", HypervisorProcessIdentity{}, false},
		{"dead", HypervisorProcessIdentity{HypervisorPID: &pid}, true},
		{"live, same process", current, false},
		{"live, no identity token", HypervisorProcessIdentity{HypervisorPID: &live}, false},
		{"live, PID reused by another process", HypervisorProcessIdentity{
			HypervisorPID: &live, HypervisorStartTime: current.HypervisorStartTime + 1, HypervisorBootID: current.HypervisorBootID,
		}, true},
		{"live, recorded on an earlier boot", HypervisorProcessIdentity{
			HypervisorPID: &live, HypervisorStartTime: current.HypervisorStartTime, HypervisorBootID: "earlier-boot",
		}, true},
	}
	for _, tt := range tests {
		require.Equal(t, tt.want, hypervisorProcessGone(tt.id), tt.name)
	}
}

func TestStartTimeMismatch(t *testing.T) {
	require.False(t, startTimeMismatch(100, 100))
	require.True(t, startTimeMismatch(100, 101))
	require.False(t, startTimeMismatch(0, 101), "no recorded start time is no proof")
	require.False(t, startTimeMismatch(100, 0), "an unreadable start time is no proof")
}

// The reconciler frees an exited Firecracker's reservation. State derivation
// does not: it runs without the instance lock and could overwrite the
// reservation of a start that is under way.
func TestReconcilerReleasesExitedHypervisor(t *testing.T) {
	m, stored := exitedVMMInstance(t, "exited-vmm-admission")
	require.NoError(t, m.saveMetadata(&metadata{StoredMetadata: *stored}))

	require.False(t, admissionSocketActive(stored), "a refused socket whose hypervisor is gone is not active")
	live := HypervisorProcessIdentity{}
	live.Set(os.Getpid())
	require.True(t, admissionSocketActive(&StoredMetadata{SocketPath: stored.SocketPath, HypervisorType: stored.HypervisorType, HypervisorProcessIdentity: live}),
		"a live hypervisor keeps its reservation")

	m.setAdmissionAllocationActive(stored, true)
	m.deriveStateWithoutHydration(context.Background(), stored)
	require.Equal(t, string(StateCreated), m.admissionAllocations[stored.Id].State, "state derivation leaves admission alone")

	m.reconcileAdmissionAllocations(context.Background())
	require.Equal(t, string(StateStopped), m.admissionAllocations[stored.Id].State)
}

func TestReclaimExitedHypervisor(t *testing.T) {
	m, stored := exitedVMMInstance(t, "exited-vmm-reclaim")
	leftovers := []string{stored.SocketPath, stored.VsockSocket, stored.VsockSocket + "_52"}
	for _, f := range leftovers[1:] {
		require.NoError(t, os.WriteFile(f, nil, 0644))
	}
	writeSnapshot(t, m.paths.InstanceSnapshotLatest(stored.Id))
	writeSnapshot(t, m.paths.InstanceSnapshotBase(stored.Id))
	m.setAdmissionAllocationActive(stored, true)

	m.reclaimExitedHypervisor(context.Background(), stored)

	for _, f := range append(leftovers, m.paths.InstanceSnapshotLatest(stored.Id), m.paths.InstanceSnapshotBase(stored.Id)) {
		require.NoFileExists(t, f)
		require.NoDirExists(t, f)
	}
	require.Equal(t, string(StateStopped), m.admissionAllocations[stored.Id].State, "the reservation is freed before the start reserves again")
}

func TestReclaimLeavesOtherHypervisorsAlone(t *testing.T) {
	m, stored := exitedVMMInstance(t, "exited-vmm-other")
	stored.HypervisorType = shimGoneHypervisorType
	writeSnapshot(t, m.paths.InstanceSnapshotLatest(stored.Id))

	require.False(t, hasExitedHypervisorLeftovers(stored))
	m.reclaimExitedHypervisor(context.Background(), stored)
	require.FileExists(t, stored.SocketPath)
	require.DirExists(t, m.paths.InstanceSnapshotLatest(stored.Id))
}

// Forks of a source whose hypervisor exited take the exclusive lock, so that
// reclaimExitedHypervisor can run before the source directory is copied.
func TestForkOfExitedSourceTakesExclusiveLock(t *testing.T) {
	m, stored := exitedVMMInstance(t, "exited-vmm-fork")
	meta := &metadata{StoredMetadata: *stored}
	require.False(t, m.canPrepareForkConcurrently(meta, StateStopped))

	require.NoError(t, os.Remove(stored.SocketPath))
	require.True(t, m.canPrepareForkConcurrently(meta, StateStopped))
	require.True(t, m.canPrepareForkConcurrently(meta, StateStandby))
	require.False(t, m.canPrepareForkConcurrently(meta, StateRunning))
}

package instances

import (
	"context"
	"errors"
	"net"
	"os"
	"syscall"
	"time"

	"github.com/kernel/hypeman/lib/hypervisor"
)

// A hypervisor with LeavesSocketOnExit (Firecracker) can exit on its own, when
// the guest resets, and leave its API socket behind. The functions here
// recognise that case and finish the teardown that stopInstance would have
// done.

func leavesSocketOnExit(hvType hypervisor.Type) bool {
	caps, ok := hypervisor.CapabilitiesForType(hvType)
	return ok && caps.LeavesSocketOnExit
}

// hypervisorExited reports whether err, from dialing a Linux guest's API
// socket, shows that its hypervisor exited: nothing accepts on the socket and
// the recorded hypervisor process is gone. A timeout, or no recorded process,
// is no proof, and the state stays Unknown.
func hypervisorExited(stored *StoredMetadata, err error) bool {
	if stored.MacOS != nil || !errors.Is(err, syscall.ECONNREFUSED) || !leavesSocketOnExit(stored.HypervisorType) {
		return false
	}
	return hypervisorProcessGone(stored.HypervisorProcessIdentity)
}

// exitedHypervisorState is the state of a guest whose hypervisor exited on its
// own. It is Stopped even when a snapshot exists: a finished standby removes
// the socket, so a snapshot beside a socket left by an exit is stale. Admission
// is left to the reconciler and to reclaimExitedHypervisor, because state
// derivation runs without the instance lock.
func (m *manager) exitedHypervisorState(stored *StoredMetadata) stateResult {
	m.invalidateCachedHypervisorState(stored.Id)
	return stateResult{State: StateStopped}
}

// exitedHypervisorSocket reports whether a guest's socket file was left by a
// hypervisor that has exited, so admission stops counting it as running.
func exitedHypervisorSocket(stored *StoredMetadata) bool {
	if stored.MacOS != nil || !leavesSocketOnExit(stored.HypervisorType) {
		return false
	}
	conn, err := net.DialTimeout("unix", stored.SocketPath, time.Second)
	if err != nil {
		return hypervisorExited(stored, err)
	}
	conn.Close()
	return false
}

// hasExitedHypervisorLeftovers reports whether a Stopped instance still has
// the socket of a hypervisor that exited on its own.
func hasExitedHypervisorLeftovers(stored *StoredMetadata) bool {
	if stored.SocketPath == "" || !leavesSocketOnExit(stored.HypervisorType) {
		return false
	}
	_, err := os.Stat(stored.SocketPath)
	return err == nil
}

// reclaimExitedHypervisor finishes the teardown for a Stopped instance whose
// hypervisor exited on its own: it reaps the process, removes the sockets and
// snapshots that stopInstance would have removed, and frees the reservation.
// Without it, a start fails to bind the old vsock socket and counts the
// instance's own reservation twice, and a later standby diffs against a
// snapshot base from the previous boot. Callers hold the instance lock
// exclusively and have derived the state as Stopped.
func (m *manager) reclaimExitedHypervisor(ctx context.Context, stored *StoredMetadata) {
	if !hasExitedHypervisorLeftovers(stored) {
		return
	}
	if stored.HypervisorPID != nil {
		var status syscall.WaitStatus
		_, _ = syscall.Wait4(*stored.HypervisorPID, &status, syscall.WNOHANG, nil)
	}
	m.removeVMMLeftovers(ctx, stored)
	m.setAdmissionAllocationActive(stored, false)
}

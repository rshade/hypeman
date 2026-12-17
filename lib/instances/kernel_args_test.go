package instances

import (
	"strings"
	"testing"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/stretchr/testify/assert"
)

// Firecracker has no power-off device on x86. Its guests reboot through the
// i8042 keyboard controller instead, which is how Firecracker exits.
func TestKernelArgsRebootThroughKeyboardControllerOnFirecracker(t *testing.T) {
	m := &manager{}
	assert.Contains(t, strings.Fields(m.kernelArgs(hypervisor.TypeFirecracker)), "reboot=k")
	for _, hv := range []hypervisor.Type{
		hypervisor.TypeCloudHypervisor, hypervisor.TypeQEMU, hypervisor.TypeQEMUMicroVM, hypervisor.TypeVZ,
	} {
		assert.NotContains(t, strings.Fields(m.kernelArgs(hv)), "reboot=k", hv)
	}
}

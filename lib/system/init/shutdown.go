package main

import (
	"os"
	"strings"
	"syscall"
)

// shutdownCommand chooses the reboot(2) command that ends the VM. Firecracker
// has no power-off device on x86: powering off only halts the guest while the
// VMM keeps running. Its guests boot with reboot=k and restart through the
// i8042 keyboard controller instead, which makes Firecracker exit.
func shutdownCommand(cmdline string) int {
	for _, arg := range strings.Fields(cmdline) {
		if arg == "reboot=k" {
			return syscall.LINUX_REBOOT_CMD_RESTART
		}
	}
	return syscall.LINUX_REBOOT_CMD_POWER_OFF
}

// shutdownVM ends the VM so that its hypervisor process exits on the host.
// init uses this instead of exiting, which would panic the kernel
// ("Attempted to kill init!").
func shutdownVM() {
	syscall.Sync()
	cmdline, _ := os.ReadFile("/proc/cmdline")
	syscall.Reboot(shutdownCommand(string(cmdline)))
}

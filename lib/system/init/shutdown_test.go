package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShutdownCommand(t *testing.T) {
	tests := []struct {
		cmdline string
		want    int
	}{
		{"console=ttyS0", syscall.LINUX_REBOOT_CMD_POWER_OFF},
		{"console=ttyS0 reboot=k init_on_alloc=0\n", syscall.LINUX_REBOOT_CMD_RESTART},
		{"reboot=k", syscall.LINUX_REBOOT_CMD_RESTART},
		{"console=ttyS0 noreboot=k", syscall.LINUX_REBOOT_CMD_POWER_OFF},
		{"", syscall.LINUX_REBOOT_CMD_POWER_OFF},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, shutdownCommand(tt.cmdline), "cmdline %q", tt.cmdline)
	}
}

// Every path that ends the VM must go through shutdownVM, or Firecracker
// guests halt instead of exiting.
func TestOnlyShutdownVMCallsReboot(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	fset := token.NewFileSet()
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") || file == "shutdown.go" {
			continue
		}
		f, err := parser.ParseFile(fset, file, nil, 0)
		require.NoError(t, err)
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "Reboot" {
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "syscall" {
					t.Errorf("%s calls syscall.Reboot directly; use shutdownVM", fset.Position(sel.Pos()))
				}
			}
			return true
		})
	}
}

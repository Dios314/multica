//go:build !linux

package agent

import (
	"os/exec"
	"time"
)

// piNamespace mirrors the Linux PID-namespace ownership boundary on platforms
// that do not provide one; containment stays disabled.
type piNamespace struct{}

func piNamespaceSupported() bool { return false }

func applyPiNamespace(cmd *exec.Cmd) bool { return false }

func capturePiNamespace(pid int) *piNamespace { return nil }

func (ns *piNamespace) members() []int { return nil }

func (ns *piNamespace) waitEmpty(timeout time.Duration) error { return nil }

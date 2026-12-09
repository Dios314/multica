//go:build linux

package agent

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const piNamespaceEnv = "MULTICA_PI_PID_NS"

// piNamespace is the process-ownership boundary of one pooled runtime: every
// descendant of the runtime lives in its PID namespace, and the kernel kills
// the whole namespace when its init (the runtime process) exits. Membership is
// identified by the namespace inode, never by process name or a global reap.
type piNamespace struct {
	inode string
}

var piNamespaceSupport struct {
	once sync.Once
	ok   bool
}

func piNamespaceDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(piNamespaceEnv))) {
	case "0", "false", "off", "no":
		return true
	}
	return false
}

// piNamespaceSupported reports whether this host can create the unprivileged
// user+PID namespace. Probed once per process; a host without that capability
// keeps the previous process-group cleanup instead of failing spawns.
func piNamespaceSupported() bool {
	if piNamespaceDisabled() {
		return false
	}
	piNamespaceSupport.once.Do(func() {
		probe := exec.Command("/bin/true")
		probe.SysProcAttr = piNamespaceSysProcAttr()
		piNamespaceSupport.ok = probe.Run() == nil
		if !piNamespaceSupport.ok {
			slog.Warn("Pi warm runtime containment unavailable; falling back to process-group cleanup, "+
				"which cannot reclaim tools that leave the process group", "disable_env", piNamespaceEnv)
		}
	})
	return piNamespaceSupport.ok
}

func piNamespaceSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Cloneflags:                 uintptr(syscall.CLONE_NEWUSER | syscall.CLONE_NEWPID),
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		GidMappingsEnableSetgroups: false,
	}
}

// applyPiNamespace makes cmd the init process of a fresh PID namespace. The
// caller must still call capturePiNamespace after Start; without a captured
// inode the cleanup only reports what it can verify.
func applyPiNamespace(cmd *exec.Cmd) bool {
	if cmd == nil || !piNamespaceSupported() {
		return false
	}
	nsAttr := piNamespaceSysProcAttr()
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Cloneflags |= nsAttr.Cloneflags
	cmd.SysProcAttr.UidMappings = nsAttr.UidMappings
	cmd.SysProcAttr.GidMappings = nsAttr.GidMappings
	cmd.SysProcAttr.GidMappingsEnableSetgroups = false
	return true
}

// capturePiNamespace records the namespace of a started runtime. The runtime's
// own PID inside the namespace is 1; process-group ids stay meaningful in the
// host namespace, so the existing group signalling is unchanged.
func capturePiNamespace(pid int) *piNamespace {
	link, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/pid", pid))
	if err != nil || !strings.HasPrefix(link, "pid:[") {
		return nil
	}
	return &piNamespace{inode: link}
}

// members lists live host PIDs inside the namespace. Unreadable entries (other
// users, already-exited processes) and zombies are skipped: a zombie cannot run
// tools, and every live member of this namespace is owned by this runtime. This
// also covers the unreaped namespace init while its termination is being
// verified, so a zombie leader never blocks the proof.
func (ns *piNamespace) members() []int {
	if ns == nil || ns.inode == "" {
		return nil
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		link, err := os.Readlink("/proc/" + entry.Name() + "/ns/pid")
		if err != nil || link != ns.inode {
			continue
		}
		info, err := readCursorUnixProcessInfo(pid)
		if err != nil || info.zombie {
			continue
		}
		pids = append(pids, pid)
	}
	return pids
}

// waitEmpty verifies the boundary: once no live process carries this namespace
// inode, nothing the runtime started can still be running. Any straggler is
// killed by namespace membership only.
func (ns *piNamespace) waitEmpty(timeout time.Duration) error {
	if ns == nil || ns.inode == "" {
		return nil
	}
	deadline := time.Now().Add(timeout)
	for {
		pids := ns.members()
		if len(pids) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("pid namespace %s still has processes: %v", ns.inode, pids)
		}
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

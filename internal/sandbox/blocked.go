package sandbox

import (
	"errors"
	"os"
	"strings"
)

// ErrBlocked means that the system's AppArmor policy keeps bubblewrap from making a sandbox.
var ErrBlocked = errors.New(`AppArmor is blocking bubblewrap, as Ubuntu does by default; the README's section "Setting up the sandbox" has the fix`)

// restrictSetting holds 1 when AppArmor takes away the privileges a program gets in a user namespace of its
// own, which bubblewrap needs, unless a profile allows it.
const restrictSetting = "/proc/sys/kernel/apparmor_restrict_unprivileged_userns"

// Blocked returns ErrBlocked if output, what a failed sandbox wrote, shows that AppArmor stopped bubblewrap,
// and nil otherwise. Bubblewrap's own message names only the step that failed, which helps nobody.
func Blocked(output string) error {
	setting, err := os.ReadFile(restrictSetting)
	if err != nil {
		return nil // no AppArmor, or one that doesn't do this
	}
	return blocked(output, strings.TrimSpace(string(setting)) == "1")
}

func blocked(output string, restricted bool) error {
	if !restricted {
		return nil
	}
	for _, line := range strings.Split(output, "\n") {
		// Setting up the namespaces comes first, and fails at a step that depends on the options and version:
		// the loopback device, the user mapping, or making the namespace at all.
		msg, ok := strings.CutPrefix(line, "bwrap: ")
		if ok && (strings.HasPrefix(msg, "loopback: ") || strings.HasPrefix(msg, "setting up uid map") ||
			strings.HasPrefix(msg, "setting up gid map") || strings.HasPrefix(msg, "No permissions to creat") ||
			strings.HasPrefix(msg, "Creating new namespace failed")) {
			return ErrBlocked
		}
	}
	return nil
}

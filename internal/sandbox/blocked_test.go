package sandbox

import "testing"

func TestBlocked(t *testing.T) {
	for _, tc := range []struct {
		output     string
		restricted bool
		want       bool
	}{
		{"bwrap: loopback: Failed RTM_NEWADDR: Operation not permitted\n", true, true},
		{"bwrap: setting up uid map: Permission denied", true, true},
		{"bwrap: No permissions to create new namespace, likely because the kernel does not allow it", true, true},
		{"a warning\nbwrap: loopback: Failed RTM_NEWADDR: Operation not permitted", true, true},
		// The same failure has another cause where AppArmor doesn't do this, such as running in a container.
		{"bwrap: loopback: Failed RTM_NEWADDR: Operation not permitted", false, false},
		// These are about what was asked of bubblewrap, not whether it may run.
		{"bwrap: execvp /opt/x: No such file or directory", true, false},
		{"bwrap: Can't find source path /x: Permission denied", true, false},
		{"loopback: not from bwrap", true, false},
		{"", true, false},
	} {
		if got := blocked(tc.output, tc.restricted) != nil; got != tc.want {
			t.Errorf("blocked(%q, %v) = %v, want %v", tc.output, tc.restricted, got, tc.want)
		}
	}
}
